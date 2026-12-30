package controller

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
)

// Counts the account deletions that ended a store renewal and then stopped.
var networkRemoveStoppedAfterRenewalEndCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "account_deletion",
	Name:      "stopped_after_renewal_end_total",
	Help:      "Account deletions that ended a Stripe or Google Play renewal or closed a compute balance and then stopped, so the account remains without its renewal until it is deleted again; the log line of the same words names the network",
})

func init() {
	prometheus.MustRegister(networkRemoveStoppedAfterRenewalEndCounter)
}

// The trace of one such deletion, for support to finish: the same deletion
// made again ends only what still renews.
func observeNetworkRemoveStoppedAfterRenewalEnd(networkId server.Id, renewalsEnded int) {
	networkRemoveStoppedAfterRenewalEndCounter.Inc()
	glog.Errorf("[network]remove %s: account deletion stopped after ending a renewal (%d ended)\n", networkId, renewalsEnded)
}
