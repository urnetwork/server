package model

// st_close_runway_model.go — what the settlement close's wallets spent
// recently, for the runway report (controller/st_close_runway.go): the gas a
// signer's transactions cost, the price of the funder's newest swap and what
// its bridge sends cost in SOL. Read-only.

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// StSignerGasChargedSince is what the transactions an account created since a
// time cost or may cost it in native gas, in wei: each transaction counts once,
// at its settled native fee when one is recorded and otherwise at the most any
// of its attempts could charge (gas limit times fee cap, or gas price). An
// attempt that was only signed, or that another replaced, never charged.
func StSignerGasChargedSince(ctx context.Context, chainId uint64, fromAddress string, since time.Time) (charged *big.Int, resultErr error) {
	defer recoverStGasError(&resultErr)
	if chainId == 0 || chainId > uint64(^uint64(0)>>1) {
		return nil, errors.New("signer gas: the chain id is invalid")
	}
	var total string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT COALESCE(SUM(charge), 0)::text FROM (
				SELECT
					COALESCE(MAX(settlement.debit_wei), MAX(attempt.gas_limit::numeric * COALESCE(attempt.gas_fee_cap, attempt.gas_price)::numeric)) charge
				FROM st_transaction_intent intent
				JOIN st_transaction_attempt attempt ON attempt.intent_id = intent.intent_id
					AND attempt.status NOT IN ('signed', 'replaced')
				LEFT JOIN st_operator_native_fee_settlement settlement ON settlement.intent_id = intent.intent_id
				WHERE intent.chain_id = $1 AND intent.from_address = $2 AND intent.create_time >= $3
				GROUP BY intent.intent_id
			) charges
		`, int64(chainId), strings.ToLower(fromAddress), since.UTC()).Scan(&total))
	})
	value, ok := new(big.Int).SetString(total, 10)
	if !ok || value.Sign() < 0 {
		return nil, errors.New("signer gas: the total is invalid")
	}
	return value, nil
}

// StDemandSwapPrice is the newest swap of the funder's USDC for TAO: the USDC it
// spent and the TAO it received.
type StDemandSwapPrice struct {
	EventTime time.Time
	Epoch     uint64
	USDCMicro uint64
	TaoRao    uint64
}

// GetStDemandLastSwap is the funder's newest swap that received TAO; nil when
// none is recorded.
func GetStDemandLastSwap(ctx context.Context, deploymentKey StDeploymentKey) *StDemandSwapPrice {
	key := requireStDeploymentKey(deploymentKey)
	var swap *StDemandSwapPrice
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT event_time, epoch, data FROM st_demand_event
			WHERE deployment_key = $1 AND kind = 'swapped'
			ORDER BY event_time DESC
			LIMIT 8
		`, key)
		server.WithPgResult(result, err, func() {
			for swap == nil && result.Next() {
				var eventTime time.Time
				var epoch int64
				var raw []byte
				server.Raise(result.Scan(&eventTime, &epoch, &raw))
				var data struct {
					USDCMicro uint64 `json:"usdc_micro"`
					TaoRao    uint64 `json:"tao_rao"`
				}
				if json.Unmarshal(raw, &data) != nil || data.USDCMicro == 0 || data.TaoRao == 0 || epoch < 0 {
					continue
				}
				swap = &StDemandSwapPrice{EventTime: eventTime.UTC(), Epoch: uint64(epoch), USDCMicro: data.USDCMicro, TaoRao: data.TaoRao}
			}
		})
	})
	return swap
}

// GetStDemandBridgeSpends is what the funder's newest bridge sends spent in SOL,
// in lamports, newest first, at most limit of them. A send whose spend could not
// be read is recorded as 0 and left out.
func GetStDemandBridgeSpends(ctx context.Context, deploymentKey StDeploymentKey, limit int) []uint64 {
	key := requireStDeploymentKey(deploymentKey)
	spends := []uint64{}
	if limit <= 0 {
		return spends
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT data FROM st_demand_event
			WHERE deployment_key = $1 AND kind = 'bridged'
			ORDER BY event_time DESC
			LIMIT $2
		`, key, limit)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var raw []byte
				server.Raise(result.Scan(&raw))
				var data struct {
					Lamports uint64 `json:"lamports"`
				}
				if json.Unmarshal(raw, &data) == nil && data.Lamports > 0 {
					spends = append(spends, data.Lamports)
				}
			}
		})
	})
	return spends
}
