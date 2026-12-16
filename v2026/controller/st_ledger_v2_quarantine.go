package controller

// st_ledger_v2_quarantine.go — quarantine and commit (sn EPOCH-CLOSE-AUTONOMY.md
// A4.3, A4.4; owner decision D9, 2026-12-15: yes): past its commit window's
// midpoint, an epoch step whose build still fails on a row-level invariant
// builds again with the failing rows quarantined, commits that root, and
// records every quarantined row, so a defect in one row no longer needs a
// deploy inside the window and nothing is set aside silently.
//
// The row-level invariants are those of an epoch's two boundary bindingAt
// answers for one client (stMergeBindingBoundaryRow): two active answers that
// name different bindings, an active answer with an impossible record, or a
// missing answer. Epoch 9's root (2026-12-11) missed its window on one such
// row. The epoch step refuses them, because contradictory evidence may mean a
// bad read; the scheduled shadow close finds them days before the window
// (st_ledger_v2_shadow_schedule.go), and they page from there. If no fix has
// shipped by the window's midpoint, a quarantined row takes the validators'
// own semantics: the client is head excluded when either boundary answers
// active, exactly as the validators' head oracle reads it (sn validator
// settlement_v2_audit_chain.go, which ORs the two answers with no merge), so
// the root is the one their ledger audit computes and approves. Nothing is
// owed to the row afterwards: under the validators' rules a client active at
// either boundary earns nothing in the epoch, and no other account's balance
// is raised beyond what the validators compute. The usage, wallets and every
// other row are built as always.
//
// The audit trail, written before the root's objects are published (the
// publish records the epoch's rows, which a retry reuses with no binding read)
// and so before its commit is sent; a retry that quarantines again writes it
// again:
//   - a ledger object (st-ledger-v2-quarantine) listing each quarantined row:
//     its epoch, client, the invariant that failed, both boundary answers'
//     active flags and the head flag it got;
//   - an st_publish row of kind v2quarantine for the root's epoch naming the
//     count, the first rows and the object's reference;
//   - each row logged at Error, the v2_rows_quarantined alert once per epoch,
//     urnetwork_st_ledger_v2_quarantined_rows_total, and, from the epoch step
//     report on every task worker, urnetwork_st_ledger_v2_quarantine_timestamp_
//     seconds{epoch}, which the warp rule StLedgerV2RowsQuarantined pages on.
//
// Failures that are not one row's (a wallet mapping, a census, a read, a time
// bound) are not quarantined: there is no valid root without their rows.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The st_publish kind of an epoch's quarantine record.
const StPublishKindV2Quarantine = "v2quarantine"

// The alert raised once per epoch whose root quarantined rows.
const StLedgerV2AlertRowsQuarantined = "v2_rows_quarantined"

// The ledger object kind of a quarantine record.
const stLedgerV2QuarantineObjectKind = "st-ledger-v2-quarantine"

var stLedgerV2QuarantinedRows = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork", Subsystem: "st_ledger_v2", Name: "quarantined_rows_total",
	Help: "Provider rows this process's epoch steps quarantined in a committed root past its commit window's midpoint: a row-level invariant of the epoch's boundary binding answers failed, and the row took the validators' semantics (head excluded when either boundary answers active). Each is recorded in a v2quarantine st_publish row and a ledger object.",
})

func init() {
	prometheus.MustRegister(stLedgerV2QuarantinedRows)
}

// StLedgerV2QuarantinedRow is one quarantined row as its record lists it.
type StLedgerV2QuarantinedRow struct {
	Epoch        uint64 `json:"epoch"`
	ClientId     string `json:"client_id"`
	Reason       string `json:"reason"`
	StartActive  bool   `json:"start_active"`
	CloseActive  bool   `json:"close_active"`
	HeadExcluded bool   `json:"head_excluded"`
}

// One build's quarantine: the rows it set to the validators' semantics.
type stLedgerV2Quarantine struct {
	stateLock sync.Mutex
	rows      []*StLedgerV2QuarantinedRow
}

type stLedgerV2QuarantineKey struct{}

func withStLedgerV2Quarantine(ctx context.Context, quarantine *stLedgerV2Quarantine) context.Context {
	return context.WithValue(ctx, stLedgerV2QuarantineKey{}, quarantine)
}

// The quarantine a context carries, nil outside a quarantined build.
func stLedgerV2QuarantineOf(ctx context.Context) *stLedgerV2Quarantine {
	quarantine, _ := ctx.Value(stLedgerV2QuarantineKey{}).(*stLedgerV2Quarantine)
	return quarantine
}

func (self *stLedgerV2Quarantine) add(row *StLedgerV2QuarantinedRow) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.rows = append(self.rows, row)
}

func (self *stLedgerV2Quarantine) list() []*StLedgerV2QuarantinedRow {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*StLedgerV2QuarantinedRow{}, self.rows...)
}

// Reports whether a build failed on a row-level invariant that a quarantined
// build can set to the validators' semantics.
func stLedgerV2Quarantinable(err error) bool {
	var rowErr *stBindingRowError
	return errors.As(err, &rowErr)
}

// Reports whether an epoch step at head is past its commit window's midpoint,
// from where a build that fails on a row-level invariant is quarantined.
func stLedgerV2QuarantineDue(head uint64, end uint64, window uint64) bool {
	return end+window/2 <= head
}

// The candidates' bindings at an epoch's two boundaries in a quarantined
// build: each row merged as the epoch step merges it, and a row whose
// invariant fails set to the validators' semantics, active when either
// boundary answers active, and recorded in the quarantine. answers reads the
// same bindingAt views the merge reads, one boundary at a time.
func (self *stLedgerV2Quarantine) bindings(ctx context.Context, answers stLedgerV2BindingAnswers, candidates [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
	starts, err := answers.BindingAnswersAt(ctx, candidates, epoch, startBlock)
	if err != nil {
		return nil, err
	}
	closes := starts
	if closeBlock != startBlock {
		if closes, err = answers.BindingAnswersAt(ctx, candidates, epoch, closeBlock); err != nil {
			return nil, err
		}
	}
	if len(starts) != len(candidates) || len(closes) != len(candidates) {
		return nil, fmt.Errorf("bindingAt answers returned %d and %d rows for %d clients", len(starts), len(closes), len(candidates))
	}
	bindings := make([]*StFleetBindingState, len(candidates))
	for index := range candidates {
		merged, err := stMergeBindingBoundaryRow(index, starts[index], closes[index], epoch)
		if err == nil {
			bindings[index] = merged
			continue
		}
		if !stLedgerV2Quarantinable(err) {
			return nil, err
		}
		startActive := starts[index] != nil && starts[index].Active
		closeActive := closes[index] != nil && closes[index].Active
		quarantined := &StFleetBindingState{Active: startActive || closeActive}
		if startActive {
			copied := *starts[index]
			quarantined = &copied
		} else if closeActive {
			copied := *closes[index]
			quarantined = &copied
		}
		bindings[index] = quarantined
		row := &StLedgerV2QuarantinedRow{Epoch: epoch, ClientId: server.Id(candidates[index]).String(), Reason: err.Error(), StartActive: startActive, CloseActive: closeActive, HeadExcluded: quarantined.Active}
		self.add(row)
		glog.Errorf("[st]v2 epoch %d row of client %s QUARANTINED: %s; it takes the validators' semantics, head excluded %t (start active %t, close active %t)\n", epoch, row.ClientId, row.Reason, row.HeadExcluded, startActive, closeActive)
	}
	return bindings, nil
}

// The quarantine record a committed root's rows are listed in.
type stLedgerV2QuarantineRecord struct {
	Kind          string                      `json:"kind"`
	DeploymentKey string                      `json:"deployment_key"`
	NoId          uint64                      `json:"no_id"`
	RootEpoch     uint64                      `json:"root_epoch"`
	Time          string                      `json:"time"`
	Rule          string                      `json:"rule"`
	Rows          []*StLedgerV2QuarantinedRow `json:"rows"`
}

// stLedgerV2RecordQuarantine writes the audit trail of a root's quarantined
// rows before its objects are published: the ledger object, the v2quarantine
// row, the count and the alert. A failure is returned, and the step retries.
func stLedgerV2RecordQuarantine(ctx context.Context, cfg *StConfig, rootEpoch uint64, rows []*StLedgerV2QuarantinedRow) error {
	record := &stLedgerV2QuarantineRecord{
		Kind: stLedgerV2QuarantineObjectKind, DeploymentKey: string(cfg.DeploymentKey()), NoId: cfg.NoId, RootEpoch: rootEpoch,
		Time: server.NowUtc().Format(time.RFC3339),
		Rule: "past the commit window's midpoint, a row whose boundary binding answers fail a row-level invariant takes the validators' semantics: head excluded when either boundary answers active",
		Rows: rows,
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		return err
	}
	ref, err := PutStLedgerV2Object(ctx, encoded)
	if err != nil {
		return err
	}
	first := []string{}
	for _, row := range rows {
		if len(first) == 3 {
			break
		}
		first = append(first, fmt.Sprintf("epoch %d client %s (%s; head excluded %t)", row.Epoch, row.ClientId, row.Reason, row.HeadExcluded))
	}
	summary := fmt.Sprintf("the root of epoch %d quarantined %d rows past its window's midpoint, each set to the validators' semantics; record %s; %s", rootEpoch, len(rows), ref, strings.Join(first, "; "))
	stResolvePublish(ctx, model.AddStPublish(ctx, cfg.DeploymentKey(), rootEpoch, StPublishKindV2Quarantine), &StPublishOutcome{Status: model.StPublishStatusConfirmed, Reason: summary})
	stLedgerV2QuarantinedRows.Add(float64(len(rows)))
	stLedgerV2Alert(cfg, StLedgerV2AlertRowsQuarantined, fmt.Sprintf("epoch %d", rootEpoch), "%s", summary)
	return nil
}

// The latest quarantine record row of an epoch's rows, nil without one.
func stLedgerV2QuarantineRow(publishes []*model.StPublish) *model.StPublish {
	var latest *model.StPublish
	for _, publish := range publishes {
		if publish.Kind == StPublishKindV2Quarantine && publish.Status == model.StPublishStatusConfirmed {
			latest = publish
		}
	}
	return latest
}
