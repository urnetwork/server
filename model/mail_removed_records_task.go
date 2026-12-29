package model

// What the removal of a mail receiver owes a root that is being restored (§12.6, §12.9, I-15). A restoring root takes no
// write and the removal commits without one, as one that taskworker's queue brought back from the backup does, since the
// restore holds api alone. The effects that end the receiver's TLSA and its direct MX then schedule one task a network in
// the removal's own transaction, and it writes both from the rows that the removal left, once the root takes writes. A
// removed sender's DKIM selectors need none: key expiry takes them (smtp_api_model.go).

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

type RemovedMailRecordsSettings struct {
	// How long the task waits before it runs, and again while the root still restores: one minute, against a restore's
	// many. Non-positive runs it at once.
	RetryDelay time.Duration
	// The longest one run may take.
	MaxTime time.Duration
}

func DefaultRemovedMailRecordsSettings() *RemovedMailRecordsSettings {
	return &RemovedMailRecordsSettings{
		RetryDelay: time.Minute,
		MaxTime:    5 * time.Minute,
	}
}

type WriteRemovedMailRecordsArgs struct {
	NetworkId server.Id `json:"network_id"`
}

type WriteRemovedMailRecordsResult struct{}

var errRemovedMailRecordsRestoring = errors.New("a dns root of the network's is restoring")

func scheduleRemovedMailRecordsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	settings := DefaultRemovedMailRecordsSettings()
	owner := session.NewLocalClientSession(ctx, "", nil)
	defer owner.Cancel()
	task.ScheduleTaskInTx(
		tx,
		WriteRemovedMailRecordsTask,
		&WriteRemovedMailRecordsArgs{NetworkId: networkId},
		owner,
		task.RunOnce("write_removed_mail_records", networkId),
		task.RunAt(server.NowUtc().Add(settings.RetryDelay)),
		task.MaxTime(settings.MaxTime),
	)
}

// Writes the network's TLSA and direct MX from the keys and the receivers it has left, tried again until no root of it is
// restoring. Records that are right already take no write.
func WriteRemovedMailRecordsTask(
	args *WriteRemovedMailRecordsArgs,
	clientSession *session.ClientSession,
) (*WriteRemovedMailRecordsResult, error) {
	ctx := clientSession.Ctx
	owed := false
	returnErr := dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			isTlsaOwed, err := rebuildDnsTlsaInTx(ctx, tx, args.NetworkId)
			if err != nil {
				panic(dnsWriteRefusal{err: err})
			}
			isMxOwed, err := repointRemovedDirectMxInTx(ctx, tx, args.NetworkId)
			if err != nil {
				panic(dnsWriteRefusal{err: err})
			}
			owed = isTlsaOwed || isMxOwed
		}, server.TxReadCommitted)
	})
	if returnErr == nil && owed {
		returnErr = errRemovedMailRecordsRestoring
	}
	if returnErr != nil {
		return nil, task.WithRetryDelay(returnErr, DefaultRemovedMailRecordsSettings().RetryDelay)
	}
	return &WriteRemovedMailRecordsResult{}, nil
}
