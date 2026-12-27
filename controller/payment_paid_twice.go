package controller

// The gauge of support's list of plans paid for twice (model/payment_paid_twice_model.go; owner decision 1601). The
// hourly payment reconciliation sets it, so it is current where urnetwork_payment_reconcile_run_timestamp_seconds is.

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

var paidTwiceWaiting = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "payment_reconcile",
	Name:      "paid_twice_waiting",
	Help:      "Compute plans and Team plans that a network paid for twice and that wait for support to decide on the money (bringyourctl payments paid-twice), when this process last ran the hourly payment reconciliation.",
})

func init() {
	prometheus.MustRegister(paidTwiceWaiting)
}

// A failed count leaves the gauge as it was.
func observePaidTwice(ctx context.Context, connOwner server.PgConn) {
	server.HandleError(func() {
		paidTwiceWaiting.Set(float64(model.CountPaidTwiceInConn(connOwner, ctx)))
	})
}
