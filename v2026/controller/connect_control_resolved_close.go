// Counts the close reports of contracts that already have their outcome.
//
// Such a report changes nothing, but each one still opens a transaction and
// locks its contract's row. contract_already_closed of
// urnetwork_connect_control_frame_failures_total says how many there are; this
// counter says which side sends them and how long after the outcome. Seconds
// after it, a report is the other side's normal close or a re-send of one that
// crossed the settlement. Long after it, a client keeps reporting a contract it
// was never told is over.
package controller

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The bounds of the age label's values, part of what the counter means: a
// close crosses its peer's settlement within the first, and a re-send after a
// reconnect arrives within the second.
const (
	resolvedCloseCrossingAge = 10 * time.Second
	resolvedCloseResendAge   = 5 * time.Minute
)

var resolvedCloseIngresses = []string{"http", "internal"}
var resolvedCloseParties = []string{model.ContractPartySource, model.ContractPartyDestination, "other"}
var resolvedCloseReports = []string{"identified", "legacy"}
var resolvedCloseKinds = []string{"final", "checkpoint"}
var resolvedCloseAges = []string{"under_10s", "under_5m", "over_5m"}

// Every label value comes from the fixed lists above, 72 series.
var resolvedCloseCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "urnetwork_connect_resolved_contract_closes_total",
		Help: "Close reports refused because their contract already has its outcome, by control ingress, the reporting client's party (other: the contract no longer names it), whether the report carries a report id (identified) or not (legacy), final or checkpoint, and the time since the outcome (over_5m also for a contract with no recorded close time).",
	},
	[]string{"ingress", "party", "report", "kind", "age"},
)

func init() {
	// materialize every bounded cell, so an explicit zero is distinguishable
	// from a server that predates the counter
	for _, ingress := range resolvedCloseIngresses {
		for _, party := range resolvedCloseParties {
			for _, report := range resolvedCloseReports {
				for _, kind := range resolvedCloseKinds {
					for _, age := range resolvedCloseAges {
						resolvedCloseCounter.WithLabelValues(ingress, party, report, kind, age)
					}
				}
			}
		}
	}
	prometheus.MustRegister(resolvedCloseCounter)
}

// Counts a failed close control when its contract already had an outcome.
// Every other failure stays with the control frame failures alone.
func recordResolvedContractClose(ctx context.Context, closeContract *protocol.CloseContract, err error) {
	var resolved *model.ContractResolvedCloseError
	if !errors.As(err, &resolved) {
		return
	}
	party := "other"
	if resolved.Party == model.ContractPartySource || resolved.Party == model.ContractPartyDestination {
		party = resolved.Party
	}
	report := "legacy"
	if 0 < len(closeContract.ReportId) {
		report = "identified"
	}
	kind := "final"
	if closeContract.Checkpoint {
		kind = "checkpoint"
	}
	age := "over_5m"
	if resolved.ResolvedAt != nil {
		// a close time of another host's clock can be ahead of this one's
		elapsed := server.NowUtc().Sub(*resolved.ResolvedAt)
		if elapsed < resolvedCloseCrossingAge {
			age = "under_10s"
		} else if elapsed < resolvedCloseResendAge {
			age = "under_5m"
		}
	}
	resolvedCloseCounter.WithLabelValues(controlFrameIngress(ctx), party, report, kind, age).Inc()
}
