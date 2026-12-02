// The placement's metrics. Every series is per process and rides the stats
// pusher's {env, service, block, host} labels. Host labels name edge hosts
// from the inventory and the load table, a closed set the size of the fleet;
// no client or address identity is a label.
package edgeplacement

import (
	"github.com/prometheus/client_golang/prometheus"
)

// Why a placement answered none.
const (
	// no snapshot yet, or the snapshot aged past ModelMaxAge
	placementMissModel = "model"
	// the control's placement is off
	placementMissOff = "off"
	// the client dials a host other than the platform host
	placementMissHost = "host"
	// no host has an address that is not held
	placementMissNoHost = "no_host"
)

// The outcome of one read of the model.
const (
	placementReadOk              = "ok"
	placementReadInventoryFailed = "inventory_failed"
	placementReadControlFailed   = "control_failed"
	placementReadLoadFailed      = "load_failed"
)

// The host label of a failed address the snapshot does not know.
const placementUnknownHost = "unknown"

// How the local preference (local.go) answered a dial of a process with a local
// host: placed on it, or why not.
const (
	// on the process's own host
	placementLocalTaken = "local"
	// the control's localPlacement is off
	placementLocalOff = "off"
	// the process's host is no edge of the inventory, or takes no arrivals: no
	// fresh load record, evacuating, or no placeable interface
	placementLocalAbsent = "absent"
	// none of the host's inventory addresses is on its own interfaces
	placementLocalUnbound = "unbound"
	// the lb does not split the flows of the host's own addresses by port
	placementLocalUnsplit = "unsplit"
	// connect's per-address limits do not exempt the host's own addresses
	placementLocalLimited = "limited"
	// at or above the band's upper edge, or the part of the arrivals that gives
	// way below it
	placementLocalBand = "band"
	// at or above the CPU ceiling, or unmeasured
	placementLocalCpu = "cpu"
	// held after a failed local dial
	placementLocalHeld = "held"
)

// An api dial answered by no fresh snapshot. The other api outcomes are the
// local ones and the causes.
const placementApiModel = "model"

// Why a dial of the local host did not carry its client.
const (
	placementCauseRefused = "refused"
	placementCauseTimeout = "timeout"
	// the limit of an address, 429
	placementCauseLimited = "rate_limited"
	// the upgrade was refused with another status, as by a draining block
	placementCauseUpgrade = "upgrade"
	placementCauseTls     = "tls"
	// no local port is left for the address
	placementCauseNoPort = "no_port"
	placementCauseOther  = "other"
)

var placementLocalOutcomes = []string{
	placementLocalTaken,
	placementLocalOff,
	placementLocalAbsent,
	placementLocalUnbound,
	placementLocalUnsplit,
	placementLocalLimited,
	placementLocalBand,
	placementLocalCpu,
	placementLocalHeld,
}

var placementCauses = []string{
	placementCauseRefused,
	placementCauseTimeout,
	placementCauseLimited,
	placementCauseUpgrade,
	placementCauseTls,
	placementCauseNoPort,
	placementCauseOther,
}

var placementsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "placements_total",
		Help:      "Platform-hosted client dials placed on an edge, by the edge host",
	},
	[]string{"edge_host"},
)

var placementMissesCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "misses_total",
		Help:      "Platform-hosted client dials left to DNS, by reason (model, off, host or no_host)",
	},
	[]string{"reason"},
)

var placementFailuresCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "dial_failures_total",
		Help:      "Placed addresses whose dial failed, by the edge host",
	},
	[]string{"edge_host"},
)

var placementReadsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "model_reads_total",
		Help:      "Reads of the load model, by outcome (ok, inventory_failed, control_failed or load_failed)",
	},
	[]string{"outcome"},
)

var placementLocalCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "local_total",
		Help:      "Dials of a process that prefers its own edge host, by outcome: local (placed on it) or why not (off, absent, unbound, unsplit, limited, band, cpu or held)",
	},
	[]string{"outcome"},
)

var placementLocalFallbacksCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "local_fallbacks_total",
		Help:      "Dials placed on the process's own edge host that connected elsewhere, by why the host did not carry them (refused, timeout, rate_limited, upgrade, tls, no_port or other)",
	},
	[]string{"cause"},
)

var placementLocalHoldsCounter = prometheus.NewCounter(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "local_holds_total",
		Help:      "Times the preference for the process's own edge host was held back after a failed dial to it",
	},
)

var placementApiDialsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "api_dials_total",
		Help:      "Dials of the api by a process that prefers its own edge host, by outcome: local (connected to it), a cause (refused, timeout, no_port or other; the dial resolved the name), or why it was not tried (model, off, absent, unbound, unsplit, limited or held)",
	},
	[]string{"outcome"},
)

var placementHostsGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "edge_placement",
		Name:      "hosts",
		Help:      "Edge hosts that can take arrivals in the latest read of the load model",
	},
)

func init() {
	for _, reason := range []string{
		placementMissModel,
		placementMissOff,
		placementMissHost,
		placementMissNoHost,
	} {
		placementMissesCounter.WithLabelValues(reason)
	}
	for _, outcome := range []string{
		placementReadOk,
		placementReadInventoryFailed,
		placementReadControlFailed,
		placementReadLoadFailed,
	} {
		placementReadsCounter.WithLabelValues(outcome)
	}
	for _, outcome := range placementLocalOutcomes {
		placementLocalCounter.WithLabelValues(outcome)
	}
	for _, cause := range placementCauses {
		placementLocalFallbacksCounter.WithLabelValues(cause)
	}
	placementApiDialsCounter.WithLabelValues(placementLocalTaken)
	prometheus.MustRegister(
		placementsCounter,
		placementMissesCounter,
		placementFailuresCounter,
		placementReadsCounter,
		placementLocalCounter,
		placementLocalFallbacksCounter,
		placementLocalHoldsCounter,
		placementApiDialsCounter,
		placementHostsGauge,
	)
}
