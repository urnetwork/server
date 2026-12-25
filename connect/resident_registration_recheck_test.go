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

	stateLock sync.Mutex
	// clients whose record is gone, and whether the registry answers at all
	absent     map[server.Id]bool
	unanswered bool
	// each client's looks, from start
	looks map[server.Id][]time.Duration
	reads int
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
			exchange: &Exchange{settings: settings, timerSweep: sweep.sweep, residents: map[server.Id]*Resident{}},
			start:    time.Now(),
			absent:   map[server.Id]bool{},
			looks:    map[server.Id][]time.Duration{},
		}
		fixture.exchange.refreshResidentRegistrationForTest = func(resident *Resident) bool {
			fixture.stateLock.Lock()
			defer fixture.stateLock.Unlock()
			fixture.looks[resident.clientId] = append(fixture.looks[resident.clientId], time.Since(fixture.start))
			// as production reads it: no answer is no record
			return !fixture.unanswered && !fixture.absent[resident.clientId]
		}
		fixture.exchange.residentRecordAbsentForTest = func(clientId server.Id) bool {
			fixture.stateLock.Lock()
			defer fixture.stateLock.Unlock()
			fixture.reads += 1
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
		defer func() {
			cancel()
			loops.Wait()
			for _, resident := range fixture.residents {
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

func (self *residentRecheckFixture) looksOf(i int) []time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]time.Duration{}, self.looks[self.residents[i].clientId]...)
}

// Every resident is made again shortly after the first one found that the registry lost its data, where the last one's
// own look would have come 40 s later, longer than its client's peers wait for it.
func TestResidentsLookAgainOnceTheRegistryLostTheirRecords(t *testing.T) {
	runResidentRecheckFixture(t, nil, func(t *testing.T, fixture *residentRecheckFixture) {
		interval := fixture.exchange.settings.ExchangeResidentTtl / 4
		fixture.sleepUntil(interval - 5*time.Second)
		fixture.lose(false, fixture.residents...)
		fixture.sleepUntil(interval + time.Second)
		for i, resident := range fixture.residents {
			looks := fixture.looksOf(i)
			if len(looks) != 1 || looks[0] < interval || interval+time.Second < looks[0] {
				t.Errorf("resident %d looked at %v, want once within a second of %s", i, looks, interval)
			}
			if resident.ctx.Err() == nil {
				t.Errorf("resident %d serves on without a record", i)
			}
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
		for i := range fixture.residents {
			if looks := fixture.looksOf(i); len(looks) != 1 {
				t.Errorf("resident %d looked at %v, want once within the spread", i, looks)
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
					looks, want := fixture.looksOf(i), interval+time.Duration(i)*residentRecheckTestApart
					if len(looks) != 1 || looks[0] < want {
						t.Errorf("resident %d looked at %v, want its own time %s", i, looks, want)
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
		if len(fixture.looksOf(0)) != 1 || len(fixture.looksOf(1)) != 0 || fixture.reads != 0 {
			t.Errorf("looks %v and %v, %d reads", fixture.looksOf(0), fixture.looksOf(1), fixture.reads)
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
		for i := range fixture.residents {
			if looks := fixture.looksOf(i); len(looks) != 0 {
				t.Fatalf("resident %d looked at %v with every record there", i, looks)
			}
		}

		// no answer is no loss
		fixture.lose(true, fixture.residents...)
		fixture.refuseMessage(sender)
		time.Sleep(time.Second)
		if looks := fixture.looksOf(1); len(looks) != 0 {
			t.Fatalf("a resident looked at %v while the registry did not answer", looks)
		}

		fixture.lose(false)
		fixture.refuseMessage(sender)
		time.Sleep(time.Second)
		synctest.Wait()
		for i, resident := range fixture.residents {
			if looks := fixture.looksOf(i); len(looks) != 1 || resident.ctx.Err() == nil {
				t.Errorf("resident %d looked at %v, ended %t, want one look that ends it", i, looks, resident.ctx.Err() != nil)
			}
		}
	})
}
