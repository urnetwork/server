// Attribute each ledger operation to the verified client or the key that
// launched its enclave. Keep the attribution through settlement and recovery.

package model

import (
	"context"
	"crypto/sha256"
	"time"

	operator "github.com/urnetwork/operator-core"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
)

// The server owns key policy and usage for both compute and taskworker.
type agentComputeAccounting struct{}

// The sidecar ledger also runs on standalone hosts without accounts.
func init() {
	sidecarmodel.RegisterComputeAgentAccounting(&agentComputeAccounting{})
}

// Identifies the issuer of the initial enclave claim in this request.
type agentEnclaveOwnerKey struct{}

// The key authenticated by the hosted tool that created this enclave.
type agentEnclaveOwner struct {
	networkId   server.Id
	apiKeyId    server.Id
	listingSafe bool
}

// Attach the issuer only for the initial claim. A successor inherits its
// original owner's key, independent of the caller who initiated a replacement.
func WithAgentEnclaveOwner(ctx context.Context, networkId server.Id, apiKeyId server.Id, listingSafe bool) context.Context {
	return context.WithValue(ctx, agentEnclaveOwnerKey{}, agentEnclaveOwner{networkId: networkId, apiKeyId: apiKeyId, listingSafe: listingSafe})
}

// Save the owner as part of the enclave claim before any billing can run.
func (self *agentComputeAccounting) EnclaveInTx(ctx context.Context, transaction operator.DbTx, networkId server.Id, enclaveId server.Id, sidecarId server.Id, previous server.Id) error {
	tx, ok := core.ServerTxOf(transaction)
	if !ok {
		return nil
	}
	if previous != (server.Id{}) {
		server.RaisePgResult(tx.Exec(ctx, `
            INSERT INTO agent_enclave_owner (network_id,enclave_id,sidecar_id,api_key_id,listing_safe)
            SELECT network_id,$3,$4,api_key_id,listing_safe FROM agent_enclave_owner
            WHERE network_id=$1 AND enclave_id=$2
            ON CONFLICT (network_id,enclave_id) DO NOTHING
        `, networkId, previous, enclaveId, sidecarId))
		return nil
	}
	owner, found := ctx.Value(agentEnclaveOwnerKey{}).(agentEnclaveOwner)
	if !found {
		return nil
	}
	if owner.networkId != networkId || agentSpendKeyInTx(ctx, tx, &AgentSpend{NetworkId: networkId, ApiKeyId: &owner.apiKeyId}, server.NowUtc()) != "" {
		return sidecarmodel.ErrComputeAgentBudget
	}
	server.RaisePgResult(tx.Exec(ctx, `
        INSERT INTO agent_enclave_owner (network_id,enclave_id,sidecar_id,api_key_id,listing_safe) VALUES ($1,$2,$3,$4,$5)
    `, networkId, enclaveId, sidecarId, owner.apiKeyId, owner.listingSafe))
	return nil
}

// The operation id is stable across provider retries and taskworker restarts.
// Domain separate it from the digest of a signed payment.
func agentComputeSpendId(opKey server.Id) []byte {
	id := sha256.Sum256(append([]byte("compute/"), opKey.Bytes()...))
	return id[:]
}

// Reserve against the same key budgets as purchases. Use the issuing client
// when present, then the enclave's own durable attribution for metered work.
func (self *agentComputeAccounting) OpenInTx(ctx context.Context, transaction operator.DbTx, op *sidecarmodel.ComputeOp, clientId server.Id) error {
	tx, ok := core.ServerTxOf(transaction)
	if !ok {
		return nil
	}
	if op.State == sidecarmodel.ComputeOpStateSettled && op.Outcome != nil && op.Outcome.AmountNanoUsd < 0 {
		// A refund names the original charge, even after its client is
		// gone. Keep the call count and return only the refunded spend.
		server.RaisePgResult(tx.Exec(ctx, `
            WITH refund AS (
                INSERT INTO agent_spend (spend_id,network_id,api_key_id,kind,sku_id,amount_nano_usd,
                    credit_nano_usd,admitted_at,charge_nano_usd,state,update_time)
                SELECT $1,network_id,api_key_id,'refund','',0,0,admitted_at,LEAST(charge_nano_usd,$4),'posted',$5
                FROM agent_spend WHERE network_id=$2 AND spend_id=$3 AND state='posted' AND kind NOT IN ('refund','payment')
                ON CONFLICT (spend_id) DO NOTHING
                RETURNING network_id,api_key_id,admitted_at,charge_nano_usd
            )
            UPDATE account_api_key_usage_day u SET
                charge_nano_usd=GREATEST(0,u.charge_nano_usd-r.charge_nano_usd),update_time=$5
            FROM refund r WHERE u.network_id=r.network_id AND u.api_key_id=r.api_key_id AND u.day=r.admitted_at::date
        `, agentComputeSpendId(op.OpKey), op.NetworkId, agentComputeSpendId(op.SubjectRef), -op.Outcome.AmountNanoUsd, server.NowUtc()))
		return nil
	}
	var key *server.Id
	server.Raise(tx.QueryRow(ctx, `
        SELECT COALESCE(
            (SELECT api_key_id FROM account_api_key_client WHERE network_id=$1 AND client_id=$2),
            (SELECT api_key_id FROM agent_enclave_owner WHERE network_id=$1 AND enclave_id=$3),
            (SELECT api_key_id FROM agent_enclave_owner WHERE network_id=$1 AND sidecar_id=$4)
        )
    `, op.NetworkId, clientId, op.EnclaveId, op.SidecarId).Scan(&key))
	if key == nil {
		return nil
	}
	if op.State == sidecarmodel.ComputeOpStateSettled {
		// Host egress has already happened. It is metered after the
		// interval, even if the owner revoked its key in the meantime.
		server.RaisePgResult(tx.Exec(ctx, `
            INSERT INTO agent_spend (spend_id,network_id,api_key_id,kind,sku_id,amount_nano_usd,
                credit_nano_usd,admitted_at,state,update_time)
            VALUES ($1,$2,$3,$4,'',0,0,$5,'held',$6)
            ON CONFLICT (spend_id) DO NOTHING
        `, agentComputeSpendId(op.OpKey), op.NetworkId, key, op.Kind.String(), op.StartTime, server.NowUtc()))
		return nil
	}
	amount := max(op.HoldNanoUsd, op.ReserveNanoUsd)
	if op.CostliestNanoUsd != nil {
		amount = max(amount, *op.CostliestNanoUsd)
	}
	request := &AgentSpend{
		Id: agentComputeSpendId(op.OpKey), NetworkId: op.NetworkId, ApiKeyId: key,
		Kind: op.Kind.String(), AmountNanoUsd: amount,
	}
	prior, refusal := ReserveAgentSpendInTx(ctx, tx, request, op.StartTime, 0, nil)
	if refusal != "" || prior != nil {
		return sidecarmodel.ErrComputeAgentBudget
	}
	return nil
}

// A launch sometimes moves its reserved first interval to the actual start.
// Move the same hold in its transaction without reserving another interval.
func (self *agentComputeAccounting) TransferInTx(ctx context.Context, transaction operator.DbTx, source *sidecarmodel.ComputeOp, destination *sidecarmodel.ComputeOp) error {
	if tx, ok := core.ServerTxOf(transaction); ok {
		server.RaisePgResult(tx.Exec(ctx, `
            UPDATE agent_spend SET spend_id=$3,update_time=$4
            WHERE network_id=$1 AND spend_id=$2 AND state='held'
        `, source.NetworkId, agentComputeSpendId(source.OpKey), agentComputeSpendId(destination.OpKey), server.NowUtc()))
	}
	return nil
}

// Only a held operation can move a counter. Posting the actual charge and
// releasing any unused estimate are part of the same commit.
func (self *agentComputeAccounting) FinishInTx(ctx context.Context, transaction operator.DbTx, op *sidecarmodel.ComputeOp) error {
	tx, ok := core.ServerTxOf(transaction)
	if !ok {
		return nil
	}
	id := agentComputeSpendId(op.OpKey)
	if op.State == sidecarmodel.ComputeOpStateVoid {
		server.RaisePgResult(tx.Exec(ctx, `
            UPDATE agent_spend SET state='refused',update_time=$3
            WHERE network_id=$1 AND spend_id=$2 AND state='held'
        `, op.NetworkId, id, server.NowUtc()))
		return nil
	}
	if op.Outcome == nil {
		return sidecarmodel.ErrComputeOpArgs
	}
	delta := &ApiKeyUsageDelta{ChargeNanoUsd: op.Outcome.AmountNanoUsd}
	switch op.Kind {
	case sidecarmodel.ComputeChargeKindInference:
		delta.ModelCalls = 1
	case sidecarmodel.ComputeChargeKindWebSearch:
		delta.Searches = op.Outcome.Units.Searches
	case sidecarmodel.ComputeChargeKindEnclaveRun:
		delta.EnclaveSeconds = op.Outcome.Units.Seconds
	}
	var key *server.Id
	var at time.Time
	rows, err := tx.Query(ctx, `
        UPDATE agent_spend SET state='posted',update_time=$3,charge_nano_usd=$4,
            model_calls=$5,searches=$6,enclave_seconds=$7
        WHERE network_id=$1 AND spend_id=$2 AND state='held'
        RETURNING api_key_id,admitted_at
    `, op.NetworkId, id, server.NowUtc(), delta.ChargeNanoUsd, delta.ModelCalls, delta.Searches, delta.EnclaveSeconds)
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			server.Raise(rows.Scan(&key, &at))
		}
	})
	if key != nil {
		addApiKeyUsageInTx(ctx, tx, op.NetworkId, *key, at, delta)
	}
	return nil
}

// Resolve an authenticated compute client only when it asks for credit.
// An enclave keeps its store restrictions even after a replacement.
func AgentComputeKey(ctx context.Context, networkId server.Id, clientId server.Id, sidecarId server.Id) (key *server.Id, listingSafe bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
            SELECT COALESCE(
                (SELECT api_key_id FROM account_api_key_client WHERE network_id=$1 AND client_id=$2),
                (SELECT api_key_id FROM agent_enclave_owner WHERE network_id=$1 AND sidecar_id=$3)
            ),EXISTS(SELECT 1 FROM agent_enclave_owner WHERE network_id=$1 AND sidecar_id=$3 AND listing_safe)
        `, networkId, clientId, sidecarId).Scan(&key, &listingSafe))
	})
	return
}
