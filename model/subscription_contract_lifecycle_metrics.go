// Counts first persisted opens and terminal closes at their commit owners.
package model

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/server"
)

// Process-local counters count acknowledged commits, including zero-byte and
// no-escrow contracts. Reuse, rollback and terminal replay add no event. A close
// includes quarantine and deletion of an unresolved contract; deleting an
// existing terminal outcome cannot close it again. These are not crash-durable
// history and do not assert that Redis debit rows already applied.
var contractOpenedCounter server.TxCommitCounter
var contractClosedCounter server.TxCommitCounter

// Receiver checkpoints completed as finals because a sender final covered by
// them authorized settlement on the report path.
var contractCoveredCheckpointCounter server.TxCommitCounter

var contractOpenedMetric = prometheus.NewCounterFunc(prometheus.CounterOpts{
	Name: "urnetwork_contract_opened_total",
	Help: "First contract inserts observed after a successful transaction commit reply. Includes every reservation backend; excludes reuse and rolled-back attempts.",
}, func() float64 { return float64(contractOpenedCounter.ConfirmedCount()) })

var contractClosedMetric = prometheus.NewCounterFunc(prometheus.CounterOpts{
	Name: "urnetwork_contract_closed_total",
	Help: "First terminal contract transitions observed after a successful transaction commit reply, including malformed quarantine and deletion without a prior outcome. This is terminal closure, not completion of asynchronous financial projections.",
}, func() float64 { return float64(contractClosedCounter.ConfirmedCount()) })

// Unused contracts settled in the sender's zero final because the receiver
// never reported (owner, 2026-10-28).
var contractZeroFinalSettledCounter server.TxCommitCounter

var contractZeroFinalSettledMetric = prometheus.NewCounterFunc(prometheus.CounterOpts{
	Name: "urnetwork_contract_zero_final_settled_total",
	Help: "Unused contracts settled on the report path: the sender's final reported zero bytes and the receiver had not reported, observed after a successful settlement commit.",
}, func() float64 { return float64(contractZeroFinalSettledCounter.ConfirmedCount()) })

var contractCoveredCheckpointMetric = prometheus.NewCounterFunc(prometheus.CounterOpts{
	Name: "urnetwork_contract_covered_checkpoint_total",
	Help: "Receiver checkpoints completed as finals because they covered the sender's final acked bytes, observed after a successful settlement commit on the report path.",
}, func() float64 { return float64(contractCoveredCheckpointCounter.ConfirmedCount()) })

// Sender finals above the receiver's checkpoint. Each left its contract open
// and asked the receiver for its final (CLIENTCLOSE.md section 1).
var contractReceiverBehindAskedCounter server.TxCommitCounter

var contractReceiverBehindAskedMetric = prometheus.NewCounterFunc(prometheus.CounterOpts{
	Name: "urnetwork_contract_receiver_behind_asked_total",
	Help: "Sender finals above the receiver's checkpoint, which left the contract open and asked the receiver for its final, observed after a successful report commit.",
}, func() float64 { return float64(contractReceiverBehindAskedCounter.ConfirmedCount()) })

// The contracts among them that got no such report in time.
var contractReceiverBehindExpiredCounter server.TxCommitCounter

var contractReceiverBehindExpiredMetric = prometheus.NewCounterFunc(prometheus.CounterOpts{
	Name: "urnetwork_contract_receiver_behind_expired_total",
	Help: "Contracts the expiry sweep or the deadline ended while the receiver's last report was a checkpoint below the sender's final, observed after a successful commit.",
}, func() float64 { return float64(contractReceiverBehindExpiredCounter.ConfirmedCount()) })

// Counts a contract whose expiry begins, or whose deadline ends it, on these
// reports, when the receiver's is a checkpoint below the sender's final.
func countContractReceiverBehindExpiryInTx(tx server.PgTx, reports map[ContractParty]contractUsageClose) {
	source, sourceOk := reports[ContractPartySource]
	destination, destinationOk := reports[ContractPartyDestination]
	if sourceOk && !source.Checkpoint && destinationOk && destination.Checkpoint && destination.ByteCount < source.ByteCount {
		server.AddTxCommitCount(tx, &contractReceiverBehindExpiredCounter, 1)
	}
}

func init() {
	prometheus.MustRegister(contractOpenedMetric, contractClosedMetric, contractCoveredCheckpointMetric, contractZeroFinalSettledMetric,
		contractReceiverBehindAskedMetric, contractReceiverBehindExpiredMetric)
}
