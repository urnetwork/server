// The residents' looks at their records after the registry lost some
// (resident_registration_recheck.go), in a synctest bubble: the production
// refresh loops of one exchange, with the registry's answers given by the test.
package connect

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	clientconnect "github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// One exchange with a refresh loop per resident, each started apart from the last.
type residentRecheckFixture struct {
	exchange  *Exchange
	residents []*Resident
	start     time.Time
	// the client that all of addResidents' share, which end with it: one each would be thousands
	addedClient *clientconnect.Client

	stateLock sync.Mutex
	// clients whose record is gone, and whether the registry answers at all
	absent     map[server.Id]bool
	unanswered bool
	// each client's own refreshes, from start
	refreshes map[server.Id][]time.Duration
	// how often it was read whether a record is there: a sample's and the looks'
	reads int
	// set by a test: runs in each such read, before its answer
	onRead func(clientId server.Id)
}

const residentRecheckTestApart = 20 * time.Second

func runResidentRecheckFixture(t *testing.T, configure func(settings *ExchangeSettings), run func(t *testing.T, fixture *residentRecheckFixture)) {
	t.Helper()
	clientconnect.MessagePoolReturn(clientconnect.MessagePoolGet(1))
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		sweep := newBubbleTimerSweep()
		defer sweep.close()
		settings := DefaultExchangeSettings()
		if configure != nil {
			configure(settings)
		}
		fixture := &residentRecheckFixture{
			exchange:  &Exchange{settings: settings, timerSweep: sweep.sweep, residents: map[server.Id]*Resident{}},
			start:     time.Now(),
			absent:    map[server.Id]bool{},
			refreshes: map[server.Id][]time.Duration{},
		}
		fixture.exchange.refreshResidentRegistrationForTest = func(resident *Resident) bool {
			fixture.stateLock.Lock()
			defer fixture.stateLock.Unlock()
			fixture.refreshes[resident.clientId] = append(fixture.refreshes[resident.clientId], time.Since(fixture.start))
			// as production reads it: no answer is no record
			return !fixture.unanswered && !fixture.absent[resident.clientId]
		}
		fixture.exchange.residentRecordAbsentForTest = func(clientId server.Id) bool {
			onRead := func() func(clientId server.Id) {
				fixture.stateLock.Lock()
				defer fixture.stateLock.Unlock()
				fixture.reads += 1
				return fixture.onRead
			}()
			if onRead != nil {
				onRead(clientId)
			}
			fixture.stateLock.Lock()
			defer fixture.stateLock.Unlock()
			return !fixture.unanswered && fixture.absent[clientId]
		}
		var loops sync.WaitGroup
		for i := range 3 {
			if 0 < i {
				time.Sleep(residentRecheckTestApart)
			}
			resident := newResidentCallbackLifecycleFixture(t, parent, settings)
			resident.exchange = fixture.exchange
			fixture.residents = append(fixture.residents, resident)
			fixture.exchange.stateLock.Lock()
			fixture.exchange.residents[resident.clientId] = resident
			fixture.exchange.stateLock.Unlock()
			loops.Go(func() { fixture.exchange.runResidentRegistrationRefresh(resident) })
		}
		// a loop follows the rechecks that start once it runs
		synctest.Wait()
		clientOwner := newResidentCallbackLifecycleFixture(t, parent, settings)
		clientOwner.exchange = fixture.exchange
		fixture.addedClient = clientOwner.client
		defer func() {
			cancel()
			loops.Wait()
			for _, resident := range append([]*Resident{clientOwner}, fixture.residents...) {
				if err := resident.CloseAndWait(context.Background()); err != nil {
					t.Error(err)
				}
			}
			if count := sweep.ownerArmedCount(); count != 0 {
				t.Errorf("%d timers armed after every refresh loop returned", count)
			}
		}()
		run(t, fixture)
	})
}

// The registry's answers from now on.
func (self *residentRecheckFixture) lose(unanswered bool, residents ...*Resident) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.unanswered = unanswered
	for _, resident := range residents {
		self.absent[resident.clientId] = true
	}
}

// Sleeps until at after the start.
func (self *residentRecheckFixture) sleepUntil(at time.Duration) {
	time.Sleep(time.Until(self.start.Add(at)))
	synctest.Wait()
}

func (self *residentRecheckFixture) refreshesOf(i int) []time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]time.Duration{}, self.refreshes[self.residents[i].clientId]...)
}

func (self *residentRecheckFixture) readCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.reads
}

// Adds residents that serve and are only ever looked at, each with its refresh loop where refreshed. Their loops end
// with parent.
func (self *residentRecheckFixture) addResidents(parent context.Context, loops *sync.WaitGroup, count int, refreshed bool) []*Resident {
	added := make([]*Resident, count)
	for i := range added {
		ctx, cancel := context.WithCancel(parent)
		added[i] = &Resident{ctx: ctx, cancel: cancel, exchange: self.exchange, clientId: server.NewId(), client: self.addedClient}
	}
	func() {
		self.exchange.stateLock.Lock()
		defer self.exchange.stateLock.Unlock()
		for _, resident := range added {
			self.exchange.residents[resident.clientId] = resident
		}
	}()
	if refreshed {
		for _, resident := range added {
			loops.Go(func() { self.exchange.runResidentRegistrationRefresh(resident) })
		}
		// a loop follows the rechecks that start once it runs
		synctest.Wait()
	}
	return added
}

// Every resident is made again shortly after the first one found that the registry lost its data, where the last one's
// own refresh would have come 40 s later, longer than its client's peers wait for it.
func TestResidentsLookAgainOnceTheRegistryLostTheirRecords(t *testing.T) {
	runResidentRecheckFixture(t, nil, func(t *testing.T, fixture *residentRecheckFixture) {
		interval := fixture.exchange.settings.ExchangeResidentTtl / 4
		fixture.sleepUntil(interval - 5*time.Second)
		fixture.lose(false, fixture.residents...)
		fixture.sleepUntil(interval + time.Second)
		for i, resident := range fixture.residents {
			if resident.ctx.Err() == nil {
				t.Errorf("resident %d serves on without a record", i)
			}
			// the first at its own time, the others at their looks
			want := 0
			if i == 0 {
				want = 1
			}
			if refreshes := fixture.refreshesOf(i); len(refreshes) != want {
				t.Errorf("resident %d refreshed at %v, want %d", i, refreshes, want)
			}
		}
		// the first one's own record, one of the sample, and a look of each other
		if reads := fixture.readCount(); reads != 4 {
			t.Errorf("%d reads, want 4", reads)
		}
	})
}

// Looks are spread over the interval for each resident, up to the longest spread.
func TestResidentRecheckIsSpread(t *testing.T) {
	configure := func(settings *ExchangeSettings) {
		settings.ResidentRecheckInterval = 5 * time.Second
		settings.ResidentRecheckSpread = 10 * time.Second
	}
	runResidentRecheckFixture(t, configure, func(t *testing.T, fixture *residentRecheckFixture) {
		interval := fixture.exchange.settings.ExchangeResidentTtl / 4
		fixture.sleepUntil(interval - time.Second)
		fixture.lose(false, fixture.residents...)
		fixture.sleepUntil(interval + time.Second)
		// three residents 5 s apart are 15 s, held to 10 s
		if spread := fixture.exchange.residentRecheck.spread; spread != 10*time.Second {
			t.Errorf("the looks are spread over %s", spread)
		}
		fixture.sleepUntil(interval + 11*time.Second)
		for i, resident := range fixture.residents {
			if resident.ctx.Err() == nil {
				t.Errorf("resident %d has not looked within the spread", i)
			}
		}
	})
}

// A record gone alone moves no other resident, and neither does a registry that does not answer: the others keep their
// own times.
func TestResidentRecheckNeedsMoreThanOneRecordGone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unanswered bool
		// the ended resident's own record, and with an answer a sample of both others
		reads int
	}{
		{name: "one record gone", reads: 3},
		{name: "no answer", unanswered: true, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runResidentRecheckFixture(t, nil, func(t *testing.T, fixture *residentRecheckFixture) {
				interval := fixture.exchange.settings.ExchangeResidentTtl / 4
				fixture.sleepUntil(interval - time.Second)
				fixture.lose(tc.unanswered, fixture.residents[0])
				fixture.sleepUntil(interval + time.Second)
				// back before the others' own times
				fixture.lose(false)
				if fixture.residents[0].ctx.Err() == nil {
					t.Error("the resident without a record serves on")
				}
				if fixture.reads != tc.reads {
					t.Errorf("%d reads, want %d", fixture.reads, tc.reads)
				}
				fixture.sleepUntil(interval + 2*residentRecheckTestApart + time.Second)
				for i := 1; i < len(fixture.residents); i += 1 {
					refreshes, want := fixture.refreshesOf(i), interval+time.Duration(i)*residentRecheckTestApart
					if len(refreshes) != 1 || refreshes[0] < want {
						t.Errorf("resident %d refreshed at %v, want its own time %s", i, refreshes, want)
					}
					if fixture.residents[i].ctx.Err() != nil {
						t.Errorf("resident %d ended with its record there", i)
					}
				}
			})
		})
	}
}

// A nonpositive spread leaves every resident to its own refresh.
func TestResidentRecheckOff(t *testing.T) {
	configure := func(settings *ExchangeSettings) { settings.ResidentRecheckSpread = 0 }
	runResidentRecheckFixture(t, configure, func(t *testing.T, fixture *residentRecheckFixture) {
		interval := fixture.exchange.settings.ExchangeResidentTtl / 4
		fixture.sleepUntil(interval - time.Second)
		fixture.lose(false, fixture.residents...)
		fixture.sleepUntil(interval + residentRecheckTestApart - time.Second)
		if len(fixture.refreshesOf(0)) != 1 || len(fixture.refreshesOf(1)) != 0 || fixture.reads != 0 {
			t.Errorf("refreshes %v and %v, %d reads", fixture.refreshesOf(0), fixture.refreshesOf(1), fixture.reads)
		}
	})
}

// Refuses one message of resident to a client it has no contract with, through the production path.
func (self *residentRecheckFixture) refuseMessage(resident *Resident) {
	resident.residentContractManager.readContract = residentContractReadForTest(func(context.Context, server.Id, server.Id) bool {
		return false
	})
	resident.processClientForward(clientconnect.TransferPath{
		SourceId: clientconnect.Id(resident.clientId), DestinationId: clientconnect.Id(server.NewId()),
	}, clientconnect.MessagePoolGet(64))
	synctest.Wait()
}

// A message refused for want of a contract finds a loss that no resident looks for yet, as when all of them wrote their
// records just before it. Without a loss it moves nobody, however many are refused, and costs one sample a second.
func TestRefusedMessageFindsTheLossOfResidentRecords(t *testing.T) {
	configure := func(settings *ExchangeSettings) { settings.ForwardEnforceActiveContracts = true }
	runResidentRecheckFixture(t, configure, func(t *testing.T, fixture *residentRecheckFixture) {
		sender := fixture.residents[0]
		for range 5 {
			fixture.refuseMessage(sender)
		}
		if fixture.reads != 2 {
			t.Fatalf("%d reads for five refused messages, want one sample of 2", fixture.reads)
		}
		time.Sleep(time.Second)
		fixture.refuseMessage(sender)
		if fixture.reads != 4 {
			t.Fatalf("%d reads a second later, want a second sample", fixture.reads)
		}
		time.Sleep(time.Second)
		if !fixture.exchange.residentRecheck.end.IsZero() {
			t.Fatal("the residents look at their records with every record there")
		}

		// no answer is no loss
		fixture.lose(true, fixture.residents...)
		fixture.refuseMessage(sender)
		time.Sleep(time.Second)
		if !fixture.exchange.residentRecheck.end.IsZero() {
			t.Fatal("the residents look at their records while the registry does not answer")
		}

		fixture.lose(false)
		fixture.refuseMessage(sender)
		time.Sleep(time.Second)
		synctest.Wait()
		for i, resident := range fixture.residents {
			if refreshes := fixture.refreshesOf(i); len(refreshes) != 0 || resident.ctx.Err() == nil {
				t.Errorf("resident %d refreshed at %v, ended %t, want a look that ends it", i, refreshes, resident.ctx.Err() != nil)
			}
		}
	})
}

// Clients that bring on both signs all the time, half of all with their records taken away and a message refused every
// 100 ms, cost the registry one round of looks a spread and a sample a second, and no other resident its client.
func TestResidentRecheckCostIsBounded(t *testing.T) {
	const servedCount = 5000
	const lostCount = 5000
	const elapsed = 5 * time.Minute
	runResidentRecheckFixture(t, nil, func(t *testing.T, fixture *residentRecheckFixture) {
		settings := fixture.exchange.settings
		parent, cancel := context.WithCancel(context.Background())
		var loops sync.WaitGroup
		defer func() {
			cancel()
			loops.Wait()
		}()
		served := fixture.addResidents(parent, &loops, servedCount, true)
		// they come back as fast as they end, so none of them leaves
		fixture.lose(false, fixture.addResidents(parent, &loops, lostCount, false)...)

		start, startReads := time.Now(), fixture.readCount()
		mostReads, lastReads := 0, startReads
		for time.Since(start) < elapsed {
			for range 10 {
				fixture.exchange.recheckAfterRefusedForward()
				time.Sleep(100 * time.Millisecond)
			}
			synctest.Wait()
			reads := fixture.readCount()
			mostReads = max(mostReads, reads-lastReads)
			lastReads = reads
		}
		rounds := int(elapsed/settings.ResidentRecheckSpread) + 1
		samples := int(elapsed/settings.ResidentRecheckSampleInterval) * settings.ResidentRecheckSampleCount
		residentCount := servedCount + len(fixture.residents)
		if reads := lastReads - startReads; rounds*residentCount+samples < reads || reads < residentCount {
			t.Errorf("%d reads in %s for %d residents, want at least one round and at most %d", reads, elapsed, residentCount, rounds*residentCount+samples)
		}
		// a second's share of a round, with room for chance
		if most := 2 * residentCount / int(settings.ResidentRecheckSpread/time.Second); most < mostReads {
			t.Errorf("%d reads in one second, want at most %d", mostReads, most)
		}
		interval := settings.ExchangeResidentTtl / 4
		for _, resident := range served {
			if resident.ctx.Err() != nil {
				t.Fatal("a resident whose record is there ended")
			}
			// the looks leave its own refreshes at their times
			if count := len(fixture.refreshes[resident.clientId]); count != int(elapsed/interval)-1 && count != int(elapsed/interval) {
				t.Fatalf("%d refreshes in %s, want one each %s", count, elapsed, interval)
			}
		}
	})
}

// Clients whose records are taken away together, as an ACL group's change takes its members', end at their refreshes, and
// the process follows that sign once and not once for each of them.
func TestResidentsThatEndTogetherShareOneSample(t *testing.T) {
	const endedCount = 50
	// no others in the sample: one that ends too would start a recheck
	configure := func(settings *ExchangeSettings) { settings.ResidentRecheckSampleCount = 0 }
	runResidentRecheckFixture(t, configure, func(t *testing.T, fixture *residentRecheckFixture) {
		parent, cancel := context.WithCancel(context.Background())
		var loops sync.WaitGroup
		defer func() {
			cancel()
			loops.Wait()
		}()
		due := time.Since(fixture.start) + fixture.exchange.settings.ExchangeResidentTtl/4
		ended := fixture.addResidents(parent, &loops, endedCount, true)
		fixture.lose(false, ended...)
		fixture.sleepUntil(due - time.Second)
		reads := fixture.readCount()
		// well within the time after which another sample may be read
		fixture.sleepUntil(due + fixture.exchange.settings.ResidentRecheckSampleInterval/2)
		for i, resident := range ended {
			if resident.ctx.Err() == nil {
				t.Fatalf("resident %d serves on without a record", i)
			}
		}
		if count := fixture.readCount() - reads; count != 1 {
			t.Errorf("%d reads for %d residents that ended together, want the first one's own record", count, endedCount)
		}
	})
}

// A slow registry has few looks wait for it at once, whatever the number of residents, and none keeps a resident from
// its own refresh for longer than its one read takes.
func TestResidentLooksLeaveASlowRegistryRoom(t *testing.T) {
	const readTime = 10 * time.Second
	configure := func(settings *ExchangeSettings) { settings.ResidentRecheckMaxReadCount = 4 }
	runResidentRecheckFixture(t, configure, func(t *testing.T, fixture *residentRecheckFixture) {
		settings := fixture.exchange.settings
		parent, cancel := context.WithCancel(context.Background())
		var loops sync.WaitGroup
		defer func() {
			cancel()
			loops.Wait()
		}()
		start := time.Since(fixture.start)
		served := fixture.addResidents(parent, &loops, 400, true)
		waiting, mostWaiting := 0, 0
		fixture.stateLock.Lock()
		fixture.onRead = func(server.Id) {
			fixture.stateLock.Lock()
			waiting += 1
			mostWaiting = max(mostWaiting, waiting)
			fixture.stateLock.Unlock()
			time.Sleep(readTime)
			fixture.stateLock.Lock()
			waiting -= 1
			fixture.stateLock.Unlock()
		}
		fixture.stateLock.Unlock()
		if !fixture.exchange.residentRecheck.start(time.Now(), 2*time.Second, 0) {
			t.Fatal("no recheck started")
		}
		interval := settings.ExchangeResidentTtl / 4
		fixture.sleepUntil(start + interval + readTime + time.Second)
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		if mostWaiting != settings.ResidentRecheckMaxReadCount {
			t.Errorf("%d looks waited for the registry at once, want %d", mostWaiting, settings.ResidentRecheckMaxReadCount)
		}
		for i, resident := range served {
			if resident.ctx.Err() != nil {
				t.Fatalf("resident %d ended with its record there", i)
			}
			if refreshes := fixture.refreshes[resident.clientId]; len(refreshes) != 1 {
				t.Fatalf("resident %d refreshed at %v, want once near %s", i, refreshes, start+interval)
			}
		}
	})
}

// Once the looks are on their way the registry stops answering: no look ends a resident for that, and each goes on to
// its own refresh.
func TestResidentLookWithoutAnAnswerMovesNobody(t *testing.T) {
	configure := func(settings *ExchangeSettings) {
		settings.ResidentRecheckInterval = 2 * time.Second
		settings.ResidentRecheckSampleCount = 3
	}
	runResidentRecheckFixture(t, configure, func(t *testing.T, fixture *residentRecheckFixture) {
		fixture.lose(false, fixture.residents[1])
		fixture.exchange.recheckAfterRefusedForward()
		synctest.Wait()
		if fixture.exchange.residentRecheck.end.IsZero() {
			t.Fatal("no recheck started with a record gone")
		}
		fixture.lose(true)
		reads := fixture.readCount()
		time.Sleep(7 * time.Second)
		synctest.Wait()
		if looks := fixture.readCount() - reads; looks != len(fixture.residents) {
			t.Errorf("%d looks, want one of each of the %d residents", looks, len(fixture.residents))
		}
		for i, resident := range fixture.residents {
			if resident.ctx.Err() != nil {
				t.Errorf("resident %d ended without an answer", i)
			}
		}
	})
}

// A sampled resident that ends while its record is read has taken the record with it: no loss, so nobody looks.
func TestResidentThatEndsInItsSampleIsNoLoss(t *testing.T) {
	configure := func(settings *ExchangeSettings) { settings.ResidentRecheckSampleCount = 3 }
	runResidentRecheckFixture(t, configure, func(t *testing.T, fixture *residentRecheckFixture) {
		leaving := fixture.residents[1]
		fixture.stateLock.Lock()
		fixture.onRead = func(clientId server.Id) {
			if clientId == leaving.clientId {
				leaving.Cancel()
				fixture.lose(false, leaving)
			}
		}
		fixture.stateLock.Unlock()
		fixture.exchange.recheckAfterRefusedForward()
		synctest.Wait()
		if leaving.ctx.Err() == nil {
			t.Fatal("the resident was not read")
		}
		if !fixture.exchange.residentRecheck.end.IsZero() {
			t.Error("a resident that ended counted as a loss")
		}
	})
}
