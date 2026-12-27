package controller

// One network's first payment pages, one request at a time (owner decision 1601).
//
// A first plan, a compute plan or a Team's, is sold on one open page of Stripe's a network. A request looks for the page
// that is open, answers it again or closes it, and only then opens one. Two requests that looked at the same moment
// would each find none and open two, so the look and the opening are one turn: the network's lock in the database, held
// by a direct session of its own from before the look until Stripe has answered (server.QueuedOwnedRun). A process that
// stops loses its session and with it the lock, so nobody waits for a turn that nobody has. The lock holds no
// transaction and no row while Stripe is asked.
//
// A process has few direct sessions to give. A network has one of them at most, whatever it asks for and however often:
// its other requests in the process wait beside it and take no place from anybody else.
//
// Without its turn a request asks Stripe nothing and opens nothing: the person is told to try again. A database that
// moves to another machine in the middle of a turn ends it, and two pages can still be opened then. Paid both, one plan
// renews and the second payment is on support's list (compute_stripe_tier_twice.go, team_stripe_duplicate.go).

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/urnetwork/server"
)

// What a page is of. A network has a turn for each, so the page of a compute plan and a Team's can be open side by side.
const (
	paymentPageComputePlan = "payment_page_compute_plan"
	paymentPageTeamPlan    = "payment_page_team_plan"
)

// Another request of the network kept its turn for longer than a person waits.
var errPaymentPageBusy = errors.New("the network's payment page is being opened by another request")

type paymentPageSettings struct {
	// How long a request waits at most, for the network's place in this process, a session and the turn together, within
	// its own deadline.
	WaitTimeout time.Duration
	// How many networks of this process hold or wait for a turn at once. Each has a direct session of the database, of
	// which a process has 20 (db_maintenance.yml) and other work needs some.
	ProcessMaxCount int
}

// The defaults, the only place one is set.
func defaultPaymentPageSettings() *paymentPageSettings {
	return &paymentPageSettings{
		WaitTimeout:     20 * time.Second,
		ProcessMaxCount: 4,
	}
}

var paymentPageSettingsFunc = defaultPaymentPageSettings

var paymentPageSlots = make(chan struct{}, defaultPaymentPageSettings().ProcessMaxCount)

// The networks whose requests are in paymentPageAlone in this process.
var paymentPageNetworks = &paymentPagePlaces{places: map[server.Id]*paymentPagePlace{}}

// One place for each network. Safe for concurrent use.
type paymentPagePlaces struct {
	stateLock sync.Mutex
	places    map[server.Id]*paymentPagePlace
}

type paymentPagePlace struct {
	// full while a request has the place
	taken chan struct{}
	// the requests that have the place or wait for it
	requestCount int
}

// Waits for networkId's place until ctx ends. release gives it back, nil where it was not had.
func (self *paymentPagePlaces) take(ctx context.Context, networkId server.Id) (release func()) {
	self.stateLock.Lock()
	place := self.places[networkId]
	if place == nil {
		place = &paymentPagePlace{taken: make(chan struct{}, 1)}
		self.places[networkId] = place
	}
	place.requestCount += 1
	self.stateLock.Unlock()
	leave := func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		place.requestCount -= 1
		if place.requestCount == 0 {
			delete(self.places, networkId)
		}
	}
	select {
	case place.taken <- struct{}{}:
		return func() {
			<-place.taken
			leave()
		}
	case <-ctx.Done():
		leave()
		return nil
	}
}

func (self *paymentPagePlaces) requestCount(networkId server.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if place := self.places[networkId]; place != nil {
		return place.requestCount
	}
	return 0
}

// Runs open while no other request opens a page of the kind for networkId, in this process or another. An error says
// that open did not run, or that it ended in a panic.
func paymentPageAlone(ctx context.Context, kind string, networkId server.Id, open func()) (returnErr error) {
	settings := paymentPageSettingsFunc()
	endTime := time.Now().Add(settings.WaitTimeout)
	waitCtx, cancel := context.WithDeadline(ctx, endTime)
	defer cancel()
	// before a session, so a network that asks many times at once waits for itself alone
	leave := paymentPageNetworks.take(waitCtx, networkId)
	if leave == nil {
		return errPaymentPageBusy
	}
	defer leave()
	select {
	case paymentPageSlots <- struct{}{}:
	case <-waitCtx.Done():
		return errPaymentPageBusy
	}
	defer func() { <-paymentPageSlots }()
	server.HandleError(func() {
		if !server.QueuedOwnedRun(ctx, server.NewPgOwnershipKey(kind, networkId), max(0, time.Until(endTime)), func(*server.PgOwnedRun) { open() }) {
			returnErr = errPaymentPageBusy
		}
	}, func(err error) {
		returnErr = err
	})
	return
}
