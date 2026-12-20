// Debit flushing is recurring recovery work, independent of request callbacks.
package work

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

type FlushTransferDebitsArgs struct {
	Shard          int        `json:"shard"`
	AfterBalanceId *server.Id `json:"after_balance_id,omitempty"`
	// Consecutive passes before this one that found the partition empty,
	// capped where the chain backs off. A backed-off chain's idle mark may
	// still be set.
	EmptyPasses int `json:"empty_passes,omitempty"`
}
type FlushTransferDebitsResult struct{ model.TransferDebitFlushResult }

// Publishes the partition's next run at runAt, in the caller's transaction that
// owns the chain's queue key.
func scheduleFlushTransferDebits(clientSession *session.ClientSession, tx server.PgTx, args *FlushTransferDebitsArgs, runAt time.Time, settings *SettlementChainSettings) {
	task.ScheduleTaskInTx(tx, FlushTransferDebits, args, clientSession,
		task.RunOnce(model.TransferDebitFlushRunOnceKey(args.Shard)), task.RunAt(runAt), task.MaxTime(settings.MaxTime), task.RequireQueueOwnership(tx))
}
func ScheduleFlushTransferDebits(clientSession *session.ClientSession, tx server.PgTx) {
	requireSettlementStartupOwnershipInTx(clientSession.Ctx, tx, transferDebitStartupOwnershipKeys())
	settings := DefaultSettlementChainSettings()
	for shard := range model.TransferDebitShardCount {
		scheduleFlushTransferDebits(clientSession, tx, &FlushTransferDebitsArgs{Shard: shard}, settings.nextRunAt(server.NowUtc(), false, false), settings)
	}
}

// One run of a partition's chain flushes pages of at most 64 balances one after
// another (flushTransferDebitPages), each from the cursor the page before it
// left, in the run's own task and so still one run a partition at a time.
func FlushTransferDebits(args *FlushTransferDebitsArgs, clientSession *session.ClientSession) (*FlushTransferDebitsResult, error) {
	ctx := clientSession.Ctx
	return flushTransferDebitPages(ctx, args, DefaultSettlementChainSettings(), model.TransferDebitFlushPageTimeout(ctx), transferDebitRunClock(ctx),
		func(after *server.Id) (model.TransferDebitFlushResult, error) {
			return model.FlushTransferDebits(ctx, args.Shard, after, 64)
		})
}

// A private test seam replaces the clock of a run's budget. Production contexts
// carry none.
type transferDebitRunClockKey struct{}

func transferDebitRunClock(ctx context.Context) func() time.Time {
	if now, ok := ctx.Value(transferDebitRunClockKey{}).(func() time.Time); ok {
		return now
	}
	return time.Now
}

// Whether a page or a run leaves work its successor starts at once: it reported
// more, released debits, and no balance failed. A page that released nothing,
// its balances busy, or failed a balance waits the active delay instead.
func transferDebitFlushContinues(result *model.TransferDebitFlushResult) bool {
	return result.More && result.Failed == 0 && result.Released > 0
}

// Flushes pages while a page leaves work it would continue at once
// (transferDebitFlushContinues) and the run's MaxTime keeps a whole page's
// budget, pageTimeout, so the run ends within MaxTime. A run whose task
// context ended, as a drain ends it, starts no other page and hands its
// cursor to its successor.
//
// A run of one page re-queued the chain after every 64 balances, and the
// queue's turnaround to the successor's start, about 1.15 s on Main on
// 2026-12-19, came on top of each page of about 1.37 s: close to half of every
// partition's time, while a fair pass over its ~4,600 pending balances took
// three to four minutes. The pages still visit the partition's balances in key
// order from the task's cursor, and each batch still takes its rows FOR UPDATE
// SKIP LOCKED under its balance's owner.
//
// The run's result sums its pages' counts and carries its last page's cursor.
// Its More is whether its successor continues at once, so the post decides as
// it did after that page alone. A page that fails after earlier pages returns
// its error with their cursor as the retry's (task.WithRetryArgs), so the retry
// resumes after them, as the failed page's own run did.
func flushTransferDebitPages(ctx context.Context, args *FlushTransferDebitsArgs, settings *SettlementChainSettings, pageTimeout time.Duration, now func() time.Time,
	flushPage func(after *server.Id) (model.TransferDebitFlushResult, error)) (*FlushTransferDebitsResult, error) {
	start := now()
	run := &FlushTransferDebitsResult{}
	after := args.AfterBalanceId
	for pages := 0; ; pages++ {
		page, err := flushPage(after)
		if err != nil {
			if pages == 0 {
				return &FlushTransferDebitsResult{TransferDebitFlushResult: page}, err
			}
			return run, task.WithRetryArgs(err, &FlushTransferDebitsArgs{Shard: args.Shard, AfterBalanceId: after})
		}
		run.LastBalanceId = page.LastBalanceId
		run.Balances += page.Balances
		run.Applied += page.Applied
		run.Released += page.Released
		run.Busy += page.Busy
		run.Failed += page.Failed
		// a page that reports more has visited a balance, so an empty pass
		// (transferDebitFlushEmpty) still reads More false
		run.More = transferDebitFlushContinues(&page)
		if !run.More || settings.MaxTime-now().Sub(start) < pageTimeout || ctx.Err() != nil {
			return run, nil
		}
		after = page.LastBalanceId
	}
}

// Whether the pass found its partition empty: a traversal from the start of the
// partition that met no balance key at all. A traversal that resumed after a
// cursor and met the end wraps to the start at the active delay instead.
func transferDebitFlushEmpty(args *FlushTransferDebitsArgs, result *FlushTransferDebitsResult) bool {
	return args.AfterBalanceId == nil && result.LastBalanceId == nil && result.Balances == 0 && !result.More
}

func FlushTransferDebitsPost(args *FlushTransferDebitsArgs, result *FlushTransferDebitsResult, clientSession *session.ClientSession, tx server.PgTx) error {
	settings := DefaultSettlementChainSettings()
	more := transferDebitFlushContinues(&result.TransferDebitFlushResult)
	emptyPasses := settings.nextEmptyPasses(args.EmptyPasses, transferDebitFlushEmpty(args, result))
	scheduleFlushTransferDebits(clientSession, tx, &FlushTransferDebitsArgs{Shard: args.Shard, AfterBalanceId: result.LastBalanceId, EmptyPasses: emptyPasses},
		settings.nextRunAt(server.NowUtc(), more, settings.backedOff(emptyPasses)), settings)
	return nil
}

// The registered post: FlushTransferDebitsPost in the finishing transaction,
// then, once that commit has published the successor, the partition's idle
// mark. A backed-off run sets the mark and looks at the journal again: a debit
// that committed after this run's traversal but before the mark found nothing
// to clear, and the second look wakes the chain for it. The first run back at
// work clears the mark, so producers do not kick an active chain.
func FlushTransferDebitsCommitPost(args *FlushTransferDebitsArgs, result *FlushTransferDebitsResult, clientSession *session.ClientSession, tx server.PgTx) ([]server.PostFunction, error) {
	if err := FlushTransferDebitsPost(args, result, clientSession, tx); err != nil {
		return nil, err
	}
	settings := DefaultSettlementChainSettings()
	// The post's session ends with the post; the mark keeps only its values.
	ctx := context.WithoutCancel(clientSession.Ctx)
	key := model.TransferDebitFlushRunOnceKey(args.Shard)
	switch {
	case settings.backedOff(settings.nextEmptyPasses(args.EmptyPasses, transferDebitFlushEmpty(args, result))):
		return []server.PostFunction{func() any {
			// Without the mark no producer kicks the chain and it keeps its
			// idle delay. A failed second look wakes the chain rather than
			// leave a debit that no producer will kick.
			if task.MarkIdleRunOnce(ctx, key, settings.Wake) != nil {
				return nil
			}
			pending := false
			server.HandleError(func() {
				bounded, cancel := context.WithTimeout(ctx, settings.Wake.Timeout)
				defer cancel()
				pending = model.TransferDebitShardPending(bounded, args.Shard)
			}, func(error) {
				pending = true
			})
			if pending {
				_, _ = task.WakeIdleRunOnce(ctx, settings.Wake, key)
			}
			return nil
		}}, nil
	case settings.backedOff(args.EmptyPasses):
		return []server.PostFunction{func() any {
			// A failed or late clear leaves at most one needless kick, or one
			// lost kick if it lands after the next back-off's mark.
			_ = task.ClearIdleRunOnce(ctx, key, settings.Wake)
			return nil
		}}, nil
	}
	return nil, nil
}
