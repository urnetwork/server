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
// Without its turn a request asks Stripe nothing and opens nothing: the person is told to try again. A database that
// moves to another machine in the middle of a turn ends it, and two pages can still be opened then. Paid both, one plan
// renews and the second payment is on support's list (compute_stripe_tier_twice.go, team_stripe_duplicate.go).

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

// What a page is of. A network has a turn for each, so a compute plan and a Team are bought side by side.
const (
	paymentPageComputePlan = "payment_page_compute_plan"
	paymentPageTeamPlan    = "payment_page_team_plan"
)

// Another request of the network kept its turn for longer than a person waits.
var errPaymentPageBusy = errors.New("the network's payment page is being opened by another request")

type paymentPageSettings struct {
	// How long a request waits for its turn at most, within its own deadline.
	WaitTimeout time.Duration
	// How many requests of this process hold or wait for a turn at once. Each has a direct session of the database, of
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

// Runs open while no other request opens a page of the kind for networkId, in this process or another. An error says
// that open did not run, or that it ended in a panic.
func paymentPageAlone(ctx context.Context, kind string, networkId server.Id, open func()) (returnErr error) {
	settings := paymentPageSettingsFunc()
	slotCtx, cancel := context.WithTimeout(ctx, settings.WaitTimeout)
	defer cancel()
	select {
	case paymentPageSlots <- struct{}{}:
	case <-slotCtx.Done():
		return errPaymentPageBusy
	}
	defer func() { <-paymentPageSlots }()
	server.HandleError(func() {
		if !server.QueuedOwnedRun(ctx, server.NewPgOwnershipKey(kind, networkId), settings.WaitTimeout, func(*server.PgOwnedRun) { open() }) {
			returnErr = errPaymentPageBusy
		}
	}, func(err error) {
		returnErr = err
	})
	return
}
