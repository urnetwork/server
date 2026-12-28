package controller

// Metrics of the one-tap Top 200 claim that its alerts read (sn_fleet_auto.go,
// sn_fleet_relay.go). Counts, ages and amounts only: no network, client or key is a label.
// The step and the relay each run on one taskworker at a time, and a worker keeps the
// values of its last pass, so a panel or rule reads the gauges of the worker with the
// newest last pass. Panels are on the "urnetwork / sn board chain" dashboard, and the
// alert rules are in warp grafana/alerting/sn-fleet-auto.yml.

import (
	"context"
	"math/big"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/stmetagraph"
)

var snFleetRelayKeys = []string{model.SnFleetAutoRelayKeyBinding, model.SnFleetAutoRelayKeyTopUp}

var (
	snFleetAutoOpenGauge = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "open",
		Help: "Whether this process runs the claim, 1 or 0. While it's 0 nothing is scheduled, so no pass is late.",
	}, func() float64 {
		if SnFleetAutoOpen() {
			return 1
		}
		return 0
	})
	snFleetRelayLastPass = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "relay_last_pass_timestamp_seconds",
		Help: "Unix time of this worker's last relay pass, 0 before its first. One worker at a time runs it, about every two minutes.",
	})
	snFleetRelayWaiting = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "relay_waiting",
		Help: "Transactions each relay key still owes at the start of this worker's last pass, by key (binding, top_up).",
	}, []string{"key"})
	snFleetRelayOldest = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "relay_oldest_waiting_seconds",
		Help: "How long the oldest transaction each relay key still owes has been queued, or sent and not settled, at this worker's last pass, by key, 0 with none.",
	}, []string{"key"})
	snFleetRelayPayment = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "relay_payment_tao",
		Help: "About what one transaction costs each relay key now, by key: binding is a binding's gas at the current price, top_up is the live burn of a registration and its fee.",
	}, []string{"key"})
	snFleetRelayMinBalance = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "relay_min_balance_tao",
		Help: "The balance under which a relay key counts as not funded and sends nothing.",
	})
	snFleetRelayOverLimit = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "relay_over_limit_total",
		Help: "Relayed transactions refused before they were signed or sent again, since they carry more value than their key may send or pay something other than the transfer precompile. The queue makes none of these.",
	})
	snFleetTopUpRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "top_up_requests_total",
		Help: "Top-up requests by result: queued, had_one, not_prompted, no_consent, not_authorized, registered, not_open (registering this network's hotkey isn't open now), no_device (none of the network's devices could be chosen), not_needed, and three that are ours to look at: unavailable (the key isn't funded or gas is over the limit), chain (a read failed), burn_high (the burn is over the ceiling).",
	}, []string{"result"})
	snFleetAutoStepLastPass = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "step_last_pass_timestamp_seconds",
		Help: "Unix time of this worker's last pass over the claiming networks, 0 before its first. One worker at a time runs it, about every five minutes.",
	})
	snFleetAutoStepErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "step_errors_total",
		Help: "Claiming networks whose step failed in a pass. Each is tried again in the next pass.",
	})
	snFleetAutoAuthorizedNetworks = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "authorized_networks",
		Help: "Networks with a stored hotkey authorization at this worker's last pass.",
	})
	snFleetAutoEmptyNetworksGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "networks_without_device",
		Help: "Authorized networks with no bound device in the current epoch, by registered: yes (the hotkey held its UID in time for this epoch, so a paid spot is empty), no (authorized before the last whole epoch, and the hotkey still has no UID).",
	}, []string{"registered"})
	snFleetAutoHotkeyReadErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "urnetwork", Subsystem: "sn_fleet_auto", Name: "hotkey_read_errors_total",
		Help: "Censuses that couldn't read the authorized hotkeys' UIDs, by the incentive reader's reason. Until one can, a hotkey that just registered isn't seen and its devices aren't chosen.",
	}, []string{"reason"})
)

func init() {
	for _, key := range snFleetRelayKeys {
		snFleetRelayWaiting.WithLabelValues(key)
		snFleetRelayOldest.WithLabelValues(key)
	}
	for _, result := range snFleetTopUpResults {
		snFleetTopUpRequests.WithLabelValues(result)
	}
	for _, registered := range []string{"yes", "no"} {
		snFleetAutoEmptyNetworksGauge.WithLabelValues(registered)
	}
	for _, reason := range stmetagraph.Reasons {
		snFleetAutoHotkeyReadErrors.WithLabelValues(reason)
	}
	for _, kind := range []string{model.SnFleetAutoRelayBind, model.SnFleetAutoRelayRevoke, model.SnFleetAutoRelayTopUp, model.SnFleetAutoRelayCleanup} {
		for _, status := range []string{model.SnFleetAutoRelayDone, model.SnFleetAutoRelayFailed} {
			snFleetRelaySettled.WithLabelValues(kind, status)
		}
	}
	snFleetRelayMinBalance.Set(snFleetWeiToTao(defaultSnFleetRelaySettings().MinBalanceWei))
	prometheus.MustRegister(
		snFleetAutoOpenGauge,
		snFleetRelayLastPass,
		snFleetRelayWaiting,
		snFleetRelayOldest,
		snFleetRelayPayment,
		snFleetRelayMinBalance,
		snFleetRelayOverLimit,
		snFleetTopUpRequests,
		snFleetAutoStepLastPass,
		snFleetAutoStepErrors,
		snFleetAutoAuthorizedNetworks,
		snFleetAutoEmptyNetworksGauge,
		snFleetAutoHotkeyReadErrors,
	)
}

// Records what the relay starts a pass with. The keys' balances are read each pass, with
// or without work, so an empty key shows before someone's claim waits for it. A read that
// fails leaves the last value, and holds up no transaction.
func observeSnFleetRelayPass(ctx context.Context, deploymentKey model.StDeploymentKey, relayer snFleetRelayer, now time.Time) {
	server.HandleError(func() {
		keyBacklogs := model.GetSnFleetAutoRelayBacklogs(ctx, deploymentKey)
		for _, key := range snFleetRelayKeys {
			waiting, oldest := 0.0, 0.0
			if backlog := keyBacklogs[key]; backlog != nil {
				waiting, oldest = float64(backlog.Count), max(0, now.Sub(backlog.OldestTime).Seconds())
			}
			snFleetRelayWaiting.WithLabelValues(key).Set(waiting)
			snFleetRelayOldest.WithLabelValues(key).Set(oldest)
			// this sets the key's balance
			relayer.Available(ctx, key)
		}
		observeSnFleetTopUpPayment(ctx)
		snFleetRelayLastPass.Set(float64(now.Unix()))
	}, func(err error) {
		glog.Infof("[sn]fleet relay can't be measured: %s\n", err)
	})
}

func observeSnFleetTopUpPayment(ctx context.Context) {
	cfg, chain := stConfig(), snFleetAutoChainFn()
	if cfg == nil || chain == nil {
		return
	}
	burn, err := chain.RegistrationBurnRao(ctx, uint16(cfg.Netuid))
	if err != nil {
		return
	}
	fee, err := chain.RegistrationFeeRao(ctx, uint16(cfg.Netuid))
	if err != nil {
		return
	}
	payment := new(big.Int).Mul(new(big.Int).SetUint64(burn+fee+snFleetTopUpDepositRao), big.NewInt(snFleetTopUpWeiPerRao))
	snFleetRelayPayment.WithLabelValues(model.SnFleetAutoRelayKeyTopUp).Set(snFleetWeiToTao(payment))
}

func observeSnFleetAutoStep(authorized int, empty snFleetAutoEmpty, now time.Time) {
	snFleetAutoAuthorizedNetworks.Set(float64(authorized))
	snFleetAutoEmptyNetworksGauge.WithLabelValues("yes").Set(float64(empty.Registered))
	snFleetAutoEmptyNetworksGauge.WithLabelValues("no").Set(float64(empty.Unregistered))
	snFleetAutoStepLastPass.Set(float64(now.Unix()))
}
