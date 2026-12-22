// The readers' switch for the side tables of a HOT contract close (server
// contract_hot_close_schema.go; docs/HOT-CONTRACT-CLOSE.md).
//
// Each reader that the side tables serve keeps two statements: its previous
// one, which reads transfer_contract through the index the close blocks HOT
// on, and one that takes contract ids from a side table and reads each
// contract by its primary key with every original condition. It uses the side
// table only when the state row says the side table holds every row the read
// could return:
//
//   - the open set, once the fill has copied every contract that was open when
//     the triggers began (open_set_complete_time, which the fill writes after
//     its last batch);
//   - the close set, for a read whose close time window starts at or after
//     close_set_from: every close committed after the triggers is captured,
//     and a close committed before carries a close time before that bound;
//     and for every read once close_set_complete_time has passed, which the
//     operator writes when no contract that closed before close_set_from is
//     left (the reaper's horizon after the triggers, about three weeks).
//
// Before the operator's step, and while the row is absent, every reader keeps
// its previous statement, so a release that ships the readers changes nothing
// on its own. Each process reads the state on its own pooled connection,
// before the read that uses it acquires one, at most once per
// CompletionReadInterval, and the first decision waits for the first read: a
// process never guesses complete. The state row goes first in a rollback, and
// the triggers only after CompletionReadInterval and the longest read.
package model

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

type ContractHotCloseSettings struct {
	// How long a process trusts its last read of the state row. The row
	// changes at the operator's step, at the fill's end, and back only with
	// an operator's rollback, which waits this long before the triggers go.
	CompletionReadInterval time.Duration
	// Bounds one read of the state.
	CompletionReadTimeout time.Duration
}

func DefaultContractHotCloseSettings() *ContractHotCloseSettings {
	return &ContractHotCloseSettings{
		CompletionReadInterval: 30 * time.Second,
		CompletionReadTimeout:  5 * time.Second,
	}
}

// The side table a read can use.
const (
	contractHotCloseSideOpen  = "open_set"
	contractHotCloseSideClose = "close_set"
)

// Which statements a read used.
const (
	// the side table, then each contract by its primary key
	contractHotCloseReadSideTable = "side_table"
	// the previous statement, through the index the close blocks HOT on
	contractHotCloseReadLegacy = "legacy"
	// the previous statement although the close set covers the read, because
	// its reader keeps to the index for as long as that is there: an epoch's
	// usage (contract_hot_close_readers_epoch.go)
	contractHotCloseReadIndex = "index"
)

var contractHotCloseReadsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_contract_hot_close_reads_total",
	Help: "Reads of open or closed contracts that the side tables of a HOT close serve, by side (open_set or close_set) and the statements they used: side_table (the side table's contract ids, then each contract by its primary key), legacy (the transfer_contract index the close blocks HOT on, before the state row says the side table is complete for the read) or index (that index by the reader's own choice while it is there, the side table being complete: an epoch's usage reads). Legacy stays at zero in every process before the close-column indexes are dropped; index ends by itself with the drop",
}, []string{"side", "path"})

func init() {
	for _, side := range []string{contractHotCloseSideOpen, contractHotCloseSideClose} {
		for _, path := range []string{contractHotCloseReadSideTable, contractHotCloseReadLegacy} {
			contractHotCloseReadsCounter.WithLabelValues(side, path)
		}
	}
	contractHotCloseReadsCounter.WithLabelValues(contractHotCloseSideClose, contractHotCloseReadIndex)
	prometheus.MustRegister(contractHotCloseReadsCounter)
}

// The state row as a process last read it.
type contractHotCloseState struct {
	// every close committed from here on is in the close set
	closeSetFrom time.Time
	// every close is in the close set from here on; nil until no contract
	// that closed before closeSetFrom is left
	closeSetCompleteTime *time.Time
	// the open set holds every open contract from here on; nil until the fill
	// ends
	openSetCompleteTime *time.Time
}

// The state as this process last read it. Safe for concurrent use. A read
// that fails keeps the previous decision until the next read.
type contractHotCloseCompletion struct {
	settings *ContractHotCloseSettings

	stateLock sync.Mutex
	// the state row, nil while there is none
	state *contractHotCloseState
	// a read has ended, and when
	known    bool
	readTime time.Time
	// closed when the read in flight ends; nil while none is
	reading chan struct{}
}

func newContractHotCloseCompletion(settings *ContractHotCloseSettings) *contractHotCloseCompletion {
	return &contractHotCloseCompletion{
		settings: settings,
	}
}

// The process's switch for every read the side tables serve.
var contractHotCloseReads = newContractHotCloseCompletion(DefaultContractHotCloseSettings())

// The state, reading it again when the last read is older than
// CompletionReadInterval. ok is false when no read has ended and the
// caller's context ended first: the caller keeps its previous statement.
func (self *contractHotCloseCompletion) current(ctx context.Context) (state *contractHotCloseState, ok bool) {
	for {
		state, wait, refresh := func() (*contractHotCloseState, chan struct{}, bool) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.known && time.Since(self.readTime) < self.settings.CompletionReadInterval {
				return self.state, nil, false
			}
			if self.reading != nil {
				if self.known {
					// another caller reads it; keep the previous decision
					return self.state, nil, false
				}
				return nil, self.reading, false
			}
			self.reading = make(chan struct{})
			return nil, nil, true
		}()
		if refresh {
			self.refresh()
			continue
		}
		if wait != nil {
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				// the caller's own read fails on its context; never guess
				// complete
				return nil, false
			}
		}
		return state, true
	}
}

// Whether open contract reads use the open set now. Call it before acquiring
// the connection the read runs on. Counts the decision.
func (self *contractHotCloseCompletion) openSetReady(ctx context.Context) bool {
	state, ok := self.current(ctx)
	ready := ok && state != nil && state.openSetCompleteTime != nil && !server.NowUtc().Before(*state.openSetCompleteTime)
	contractHotCloseCount(contractHotCloseSideOpen, ready)
	return ready
}

// Whether a read of closes from closeFrom on uses the close set now. Call it
// before acquiring the connection the read runs on. Counts the decision.
func (self *contractHotCloseCompletion) closeSetCovers(ctx context.Context, closeFrom time.Time) bool {
	ready := self.closeSetHolds(ctx, closeFrom)
	contractHotCloseCount(contractHotCloseSideClose, ready)
	return ready
}

// Whether the close set holds every close from closeFrom on, for a reader that
// decides on more than that and counts its decision itself.
func (self *contractHotCloseCompletion) closeSetHolds(ctx context.Context, closeFrom time.Time) bool {
	state, ok := self.current(ctx)
	return ok && state != nil && (!closeFrom.Before(state.closeSetFrom) ||
		state.closeSetCompleteTime != nil && !server.NowUtc().Before(*state.closeSetCompleteTime))
}

func contractHotCloseCount(side string, sideTable bool) {
	path := contractHotCloseReadLegacy
	if sideTable {
		path = contractHotCloseReadSideTable
	}
	contractHotCloseReadsCounter.WithLabelValues(side, path).Inc()
}

// do's raise as an error, nil when do returned.
func contractHotCloseRecover(do func()) (returnErr error) {
	server.HandleError(do, func(err error) {
		returnErr = err
	})
	return
}

// Reads the state row on a connection of its own, outside the caller's
// context: one short catalog check and one row, bounded by
// CompletionReadTimeout.
func (self *contractHotCloseCompletion) refresh() {
	var state *contractHotCloseState
	readErr := contractHotCloseRecover(func() {
		readCtx, cancel := context.WithTimeout(context.Background(), self.settings.CompletionReadTimeout)
		defer cancel()
		server.Db(readCtx, func(conn server.PgConn) {
			var present bool
			server.Raise(conn.QueryRow(readCtx, `SELECT to_regclass('public.contract_hot_close_state') IS NOT NULL`).Scan(&present))
			if !present {
				return
			}
			result, err := conn.Query(readCtx, `SELECT close_set_from, close_set_complete_time, open_set_complete_time FROM contract_hot_close_state WHERE singleton`)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					state = &contractHotCloseState{}
					server.Raise(result.Scan(&state.closeSetFrom, &state.closeSetCompleteTime, &state.openSetCompleteTime))
				}
			})
		})
	})
	if readErr != nil {
		glog.Infof("[contract_hot_close]state read: %s\n", readErr)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if readErr == nil {
		self.state = state
	}
	self.known = true
	self.readTime = time.Now()
	close(self.reading)
	self.reading = nil
}

// Forgets the last read, so the next decision reads the state again. For
// tests that change the state row.
func (self *contractHotCloseCompletion) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.known = false
	self.state = nil
}

// For tests in other packages that change the state row.
func Testing_ForgetContractHotCloseState() {
	contractHotCloseReads.forget()
}
