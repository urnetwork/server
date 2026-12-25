package model

// The end of an agent key: its revoke, its deletion, its expiry, and the claim
// of the account by its verified owner, which deletes every key
// (auth_verify_claim.go). Each ends what the key opened: its clients and
// proxies are removed, so their tokens sign in nowhere, and it opens no more.
//
// One task per key removes them (RemoveEndedAgentKeyClients), published in the
// transaction that ends the key, or in the one that sets its expiry, for the
// time it expires. So no end depends on the request that made it finishing,
// and an expiry, which no request makes, ends the clients too. A revoke removes
// them itself, for its caller to see them gone, and its task removes what that
// left: a removal that failed, or was past the network's removal budget.
//
// A client is recorded to its key under a share lock on the key's policy row
// (recordApiKeyClientInTx). A revoke and a deletion write that row, and the
// task locks it before it reads the clients, so a client is either committed by
// then and removed, or refused.

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// How long after a revoke its task runs: after the revoke's own removal, so
// the two do not wait on each other's clients.
const agentKeyRevokeTaskDelay = 1 * time.Minute

const removeEndedAgentKeyClientsMaxTime = 10 * time.Minute

type RemoveEndedAgentKeyClientsArgs struct {
	NetworkId server.Id `json:"network_id"`
	ApiKeyId  server.Id `json:"api_key_id"`
}

type RemoveEndedAgentKeyClientsResult struct {
	RemovedClientCount int `json:"removed_client_count"`
	// the run's batches are spent and clients are left: the next run removes them
	More bool `json:"more,omitempty"`
	// the key has not ended, as its expiry was moved: when it will
	ExpireTime *time.Time `json:"expire_time,omitempty"`
}

// The key's end, under a lock on its policy row: exclusive for the removal,
// shared for a client the key opens. A key deleted before its deletion wrote
// the row has ended too, and so has one whose network is gone, rows and all.
func lockAgentKeyEndInTx(ctx context.Context, tx server.PgTx, apiKeyId server.Id, exclusive bool) (ended bool, expireTime *time.Time) {
	lock := "SHARE"
	if exclusive {
		lock = "UPDATE"
	}
	var deleted bool
	policy := &AgentKeyPolicy{}
	err := tx.QueryRow(
		ctx,
		`
			SELECT
				account_api_key.api_key_id IS NULL,
				account_api_key_policy.revoke_time,
				account_api_key_policy.expire_time
			FROM account_api_key_policy
			LEFT JOIN account_api_key ON
				account_api_key.api_key_id = account_api_key_policy.api_key_id
			WHERE account_api_key_policy.api_key_id = $1
			FOR `+lock+` OF account_api_key_policy
		`,
		apiKeyId,
	).Scan(&deleted, &policy.RevokeTime, &policy.ExpireTime)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	server.Raise(err)
	if deleted || !policy.UsableAt(server.NowUtc()) {
		return true, nil
	}
	return false, policy.ExpireTime
}

// Ends the deleted keys that are agent keys: their policies are revoked, so the
// clients they opened open nothing more, and their tasks remove those clients.
// A key without a policy opened no client of its own.
func endDeletedAgentKeysInTx(ctx context.Context, tx server.PgTx, networkId server.Id, apiKeyIds []server.Id) {
	now := server.NowUtc()
	agentKeyIds := []server.Id{}
	result, err := tx.Query(
		ctx,
		`
			UPDATE account_api_key_policy
			SET revoke_time = COALESCE(revoke_time, $3), update_time = $3
			WHERE api_key_id = ANY($1) AND network_id = $2
			RETURNING api_key_id
		`,
		apiKeyIds,
		networkId,
		now,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var apiKeyId server.Id
			server.Raise(result.Scan(&apiKeyId))
			agentKeyIds = append(agentKeyIds, apiKeyId)
		}
	})
	for _, apiKeyId := range agentKeyIds {
		scheduleAgentKeyEndInTx(ctx, tx, networkId, apiKeyId, now)
	}
}

// Schedules the key's task in the caller's transaction. A key has one: asked
// again before it runs, it runs at the earlier time, and a run before the key
// ends schedules the next.
func scheduleAgentKeyEndInTx(ctx context.Context, tx server.PgTx, networkId server.Id, apiKeyId server.Id, runAt time.Time) {
	clientSession := session.NewLocalClientSession(ctx, "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	task.ScheduleTaskInTx(
		tx,
		RemoveEndedAgentKeyClients,
		&RemoveEndedAgentKeyClientsArgs{NetworkId: networkId, ApiKeyId: apiKeyId},
		clientSession,
		task.RunOnce("model.RemoveEndedAgentKeyClients", apiKeyId),
		task.RunAt(runAt),
		task.MaxTime(removeEndedAgentKeyClientsMaxTime),
	)
}

// Schedules, as the task worker starts, the keys no transaction above did: one
// that ended or was given its expiry before this task existed.
func ScheduleAgentKeyEnds(clientSession *session.ClientSession, tx server.PgTx) {
	now := server.NowUtc()
	type agentKeyEnd struct {
		networkId server.Id
		apiKeyId  server.Id
		runAt     time.Time
	}
	ends := []agentKeyEnd{}
	result, err := tx.Query(
		clientSession.Ctx,
		`
			SELECT ends.network_id, ends.api_key_id, ends.run_at
			FROM (
				SELECT
					account_api_key_policy.network_id,
					account_api_key_policy.api_key_id,
					CASE
						WHEN account_api_key.api_key_id IS NULL OR account_api_key_policy.revoke_time IS NOT NULL THEN $1::timestamp
						ELSE account_api_key_policy.expire_time
					END AS run_at
				FROM account_api_key_policy
				LEFT JOIN account_api_key ON
					account_api_key.api_key_id = account_api_key_policy.api_key_id
			) ends
			WHERE
				$1 < ends.run_at OR
				ends.run_at <= $1 AND EXISTS (
					SELECT 1
					FROM account_api_key_client
					INNER JOIN network_client ON
						network_client.client_id = account_api_key_client.client_id AND
						network_client.active
					WHERE
						account_api_key_client.api_key_id = ends.api_key_id AND
						account_api_key_client.network_id = ends.network_id
				)
		`,
		now,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var end agentKeyEnd
			server.Raise(result.Scan(&end.networkId, &end.apiKeyId, &end.runAt))
			ends = append(ends, end)
		}
	})
	for _, end := range ends {
		scheduleAgentKeyEndInTx(clientSession.Ctx, tx, end.networkId, end.apiKeyId, end.runAt)
	}
}

// Removes the clients an ended key opened, as its revoke does, in batches that
// commit as they go. A key that has not ended keeps them.
func RemoveEndedAgentKeyClients(
	args *RemoveEndedAgentKeyClientsArgs,
	clientSession *session.ClientSession,
) (*RemoveEndedAgentKeyClientsResult, error) {
	ctx := clientSession.Ctx
	result := &RemoveEndedAgentKeyClientsResult{}
	ended := false
	// its own transaction: once it commits, every client opened under the
	// share lock has committed and every later one is refused
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		ended, result.ExpireTime = lockAgentKeyEndInTx(ctx, tx, args.ApiKeyId, true)
	}, server.TxReadCommitted)
	if !ended {
		return result, nil
	}
	for range RemoveNetworkClientsTaskBatchLimit {
		clientCount := 0
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			clientIds := apiKeyClientIdsInTx(ctx, tx, args.NetworkId, args.ApiKeyId)
			clientIds = clientIds[:min(len(clientIds), RemoveNetworkClientsBatchCount)]
			clientCount = len(clientIds)
			if 0 < clientCount {
				removeNetworkClientsBatchExec(ctx, tx, clientIds, args.NetworkId)
			}
		}, server.TxReadCommitted)
		result.RemovedClientCount += clientCount
		if clientCount < RemoveNetworkClientsBatchCount {
			if 0 < result.RemovedClientCount {
				glog.Infof("[api key]%s ended: removed %d of its clients\n", args.ApiKeyId, result.RemovedClientCount)
			}
			return result, nil
		}
	}
	result.More = true
	return result, nil
}

func RemoveEndedAgentKeyClientsPost(
	args *RemoveEndedAgentKeyClientsArgs,
	result *RemoveEndedAgentKeyClientsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if result.More {
		scheduleAgentKeyEndInTx(clientSession.Ctx, tx, args.NetworkId, args.ApiKeyId, server.NowUtc())
	} else if result.ExpireTime != nil {
		scheduleAgentKeyEndInTx(clientSession.Ctx, tx, args.NetworkId, args.ApiKeyId, *result.ExpireTime)
	}
	return nil
}
