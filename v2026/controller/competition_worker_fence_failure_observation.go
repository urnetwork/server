// A supervised invocation may retain one failed periodic fence owner. Facts
// are diagnostic only; no error wrapper, retry permission or global is added.
package controller

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026"
)

// This closed projection excludes store errors, query text and arguments.
// Budgets describe the selected owner return before its deferred cancellation.
type CompetitionWorkerFenceOwnerReport struct {
	Schema                     int                                  `json:"schema"`
	Boundary                   uint8                                `json:"boundary"`
	StoreCalls                 uint64                               `json:"store_calls"`
	LastStoreOutcome           uint8                                `json:"last_store_outcome"`
	ParentAtEntry              server.DbContextBudget               `json:"parent_at_entry"`
	ParentAtReturn             server.DbContextBudget               `json:"parent_at_return"`
	TotalAtReturn              server.DbContextBudget               `json:"total_at_return"`
	AttemptAtEntry             server.DbContextBudget               `json:"attempt_at_entry"`
	AttemptAtReturn            server.DbContextBudget               `json:"attempt_at_return"`
	HasConfirmedLeaseExpiry    bool                                 `json:"has_confirmed_lease_expiry"`
	ConfirmedLeaseExpiryUnixNs int64                                `json:"confirmed_lease_expiry_unix_ns"`
	StoreAttempts              []CompetitionWorkerFenceStoreAttempt `json:"store_attempts,omitempty"`
}

// One completed outer store call. Timings are cumulative client wall time
// within that call; the phase is the last entered operation, not the cause or
// the longest stage. No SQL, identifiers, raw errors, or backend state escape.
type CompetitionWorkerFenceStoreAttempt struct {
	Outcome              uint8                         `json:"outcome"`
	AtEntry              server.DbContextBudget        `json:"at_entry"`
	AtReturn             server.DbContextBudget        `json:"at_return"`
	DatabasePhase        server.DbOperationPhase       `json:"database_phase,omitempty"`
	AcquireNs            uint64                        `json:"acquire_ns,omitempty"`
	BeginNs              uint64                        `json:"begin_ns,omitempty"`
	StatementNs          uint64                        `json:"statement_ns,omitempty"`
	CommitNs             uint64                        `json:"commit_ns,omitempty"`
	RollbackNs           uint64                        `json:"rollback_ns,omitempty"`
	ReleaseNs            uint64                        `json:"release_ns,omitempty"`
	InnerRetryWaitNs     uint64                        `json:"inner_retry_wait_ns,omitempty"`
	AcquireAttempts      uint64                        `json:"acquire_attempts,omitempty"`
	AcquireSucceeded     uint64                        `json:"acquire_succeeded,omitempty"`
	BeginAttempts        uint64                        `json:"begin_attempts,omitempty"`
	BeginSucceeded       uint64                        `json:"begin_succeeded,omitempty"`
	StatementsEntered    uint64                        `json:"statements_entered,omitempty"`
	StatementsReturned   uint64                        `json:"statements_returned,omitempty"`
	StatementsSucceeded  uint64                        `json:"statements_succeeded,omitempty"`
	RollbackAttempts     uint64                        `json:"rollback_attempts,omitempty"`
	RollbackAcknowledged uint64                        `json:"rollback_acknowledged,omitempty"`
	ReleaseAttempts      uint64                        `json:"release_attempts,omitempty"`
	ReleaseReturned      uint64                        `json:"release_returned,omitempty"`
	ReleaseDisposition   server.DbTxReleaseDisposition `json:"release_disposition,omitempty"`
	PoolReturned         bool                          `json:"pool_returned,omitempty"`
	CleanupComplete      bool                          `json:"cleanup_complete,omitempty"`
}

// Only the periodic fence owner installs this attempt-local destination. The
// initial one-shot fence reads remain unchanged.
type competitionWorkerFenceStoreAttemptKey struct{}

func (self *CompetitionWorkerFenceStoreAttempt) recordDatabase(phase server.DbOperationPhase, timing server.DbTiming,
	statementTime, releaseTime time.Duration, prefix competitionSupervisorReadPrefixSnapshot, transaction server.DbTxObservationSnapshot,
) {
	self.DatabasePhase = phase
	self.AcquireNs = uint64(timing.Phases[server.DbTimingAcquire].Duration)
	self.BeginNs = uint64(timing.Phases[server.DbTimingBegin].Duration)
	self.StatementNs = uint64(statementTime)
	self.CommitNs = uint64(timing.Phases[server.DbTimingCommit].Duration)
	self.RollbackNs = uint64(timing.Phases[server.DbTimingRollback].Duration)
	self.ReleaseNs = uint64(releaseTime)
	self.InnerRetryWaitNs = uint64(timing.Phases[server.DbTimingRetryWait].Duration)
	self.AcquireAttempts, self.AcquireSucceeded = transaction.AcquireAttempts, transaction.AcquireSucceeded
	self.BeginAttempts, self.BeginSucceeded = transaction.BeginAttempts, transaction.BeginSucceeded
	self.StatementsEntered, self.StatementsReturned, self.StatementsSucceeded = prefix.count, prefix.returned, prefix.succeeded
	self.RollbackAttempts, self.RollbackAcknowledged = transaction.RollbackAttempts, transaction.RollbackAcknowledged
	self.ReleaseAttempts, self.ReleaseReturned = transaction.ReleaseAttempts, transaction.ReleaseReturned
	last := transaction.LastRelease
	self.ReleaseDisposition, self.PoolReturned, self.CleanupComplete = last.Disposition, last.PoolReturned, last.CleanupComplete
}

// Owned by one supervised call. Only its joined fence wrapper publishes; the
// caller reads after that call returns. Reuse or concurrent access is unsupported.
type CompetitionWorkerFailureObservation struct {
	workerFenceCause error
	workerFenceOwner *CompetitionWorkerFenceOwnerReport
}

// This private key cannot be supplied by an encoded request or persisted row.
type competitionWorkerFailureObservationKey struct{}

// A context value preserves the exact parent's cancellation, clock and cause.
// The caller creates one collector per supervised invocation, never per retry.
func ObserveCompetitionWorkerFailure(ctx context.Context) (context.Context, *CompetitionWorkerFailureObservation) {
	observation := &CompetitionWorkerFailureObservation{}
	return context.WithValue(ctx, competitionWorkerFailureObservationKey{}, observation), observation
}

// Exact comparable identity never relies on inspection methods or private text.
// An uncomparable original simply retains the legacy diagnostic projection.
func sameCompetitionWorkerFailureIdentity(first, second error) bool {
	return first != nil && second != nil && reflect.TypeOf(first) == reflect.TypeOf(second) && reflect.ValueOf(first).Comparable() && reflect.ValueOf(second).Comparable() && first == second
}

// Called only after the worker and reader have joined, on a selected authority
// cause return. A direct run error can never borrow a completed fence check.
func observeCompetitionWorkerFenceReturn(observation *CompetitionWorkerFailureObservation, returned, fenceError error, owner *competitionHeartbeatOwnerObservation, attempts []CompetitionWorkerFenceStoreAttempt) error {
	// Both the independent watchdog and the retry owner can return this exact
	// singleton. Equality cannot establish which won; retain legacy facts only.
	if observation == nil || owner == nil || returned == ErrLeaseLost || !sameCompetitionWorkerFailureIdentity(returned, fenceError) {
		return returned
	}
	value := owner.snapshotCopy()
	if value.Boundary == competitionHeartbeatOwnerUnknown || value.Boundary >= competitionHeartbeatOwnerSuccess {
		return returned
	}
	observation.workerFenceCause = returned
	observation.workerFenceOwner = &CompetitionWorkerFenceOwnerReport{Schema: 1, Boundary: uint8(value.Boundary), StoreCalls: value.StoreCalls,
		LastStoreOutcome: uint8(value.LastStoreOutcome), ParentAtEntry: value.ParentAtEntry, ParentAtReturn: value.ParentAtReturn,
		TotalAtReturn: value.TotalAtReturn, AttemptAtEntry: value.AttemptAtEntry, AttemptAtReturn: value.AttemptAtReturn,
		HasConfirmedLeaseExpiry: value.HasConfirmedJobExpiry, ConfirmedLeaseExpiryUnixNs: value.ConfirmedJobExpiryUnixNs,
		StoreAttempts: slices.Clone(attempts)}
	return returned
}

// A report for another error, even an equivalent wrapper, stays legacy. The
// detached value has no nested pointer that could mutate retained facts.
func (self *CompetitionWorkerFailureObservation) workerFenceSnapshot(err error) *CompetitionWorkerFenceOwnerReport {
	if self == nil || self.workerFenceOwner == nil || !sameCompetitionWorkerFailureIdentity(err, self.workerFenceCause) {
		return nil
	}
	value := *self.workerFenceOwner
	if !validCompetitionWorkerFenceOwnerReport(&value) {
		return nil
	}
	value.StoreAttempts = slices.Clone(value.StoreAttempts)
	return &value
}

// Unknown enum/text values never cross the trusted child's closed schema.
func validCompetitionWorkerFenceOwnerReport(value *CompetitionWorkerFenceOwnerReport) bool {
	if value == nil {
		return true
	}
	if value.Schema != 1 || value.Boundary == uint8(competitionHeartbeatOwnerUnknown) || value.Boundary >= uint8(competitionHeartbeatOwnerSuccess) || value.LastStoreOutcome > uint8(competitionHeartbeatStoreFailed) ||
		value.StoreCalls > uint64(defaultCompetitionSupervisorWorkerFenceSettings().Retry.LockRetry.MaximumAttempts) ||
		value.StoreCalls == 0 && value.LastStoreOutcome != uint8(competitionHeartbeatStoreNotCalled) || value.StoreCalls > 0 && value.LastStoreOutcome < uint8(competitionHeartbeatStoreSucceeded) ||
		!value.HasConfirmedLeaseExpiry && value.ConfirmedLeaseExpiryUnixNs != 0 {
		return false
	}
	for _, budget := range []server.DbContextBudget{value.ParentAtEntry, value.ParentAtReturn, value.TotalAtReturn, value.AttemptAtEntry, value.AttemptAtReturn} {
		if !validCompetitionWorkerFenceBudget(budget) {
			return false
		}
	}
	if len(value.StoreAttempts) != 0 {
		if uint64(len(value.StoreAttempts)) != value.StoreCalls {
			return false
		}
		last := value.StoreAttempts[len(value.StoreAttempts)-1]
		if last.Outcome != value.LastStoreOutcome || last.AtEntry != value.AttemptAtEntry || last.AtReturn != value.AttemptAtReturn {
			return false
		}
		for _, attempt := range value.StoreAttempts {
			if (attempt.Outcome != uint8(competitionHeartbeatStoreSucceeded) && attempt.Outcome != uint8(competitionHeartbeatStoreFailed)) ||
				!validCompetitionWorkerFenceBudget(attempt.AtEntry) || !validCompetitionWorkerFenceBudget(attempt.AtReturn) ||
				attempt.DatabasePhase > server.DbOperationPostCommit || attempt.ReleaseDisposition > server.DbTxReleaseDestroyTransferred ||
				attempt.AcquireSucceeded > attempt.AcquireAttempts || attempt.BeginSucceeded > attempt.BeginAttempts ||
				attempt.StatementsReturned > attempt.StatementsEntered || attempt.StatementsSucceeded > attempt.StatementsReturned ||
				attempt.RollbackAcknowledged > attempt.RollbackAttempts || attempt.ReleaseReturned > attempt.ReleaseAttempts {
				return false
			}
		}
	}
	return true
}

func validCompetitionWorkerFenceBudget(budget server.DbContextBudget) bool {
	switch budget.State {
	case "", "live", "deadline", "canceled", "other":
		return true
	default:
		return false
	}
}
