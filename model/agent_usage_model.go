package model

// Usage per agent key per UTC day, counts only (sidecar DESIGN-MCP.md §51.12;
// AGENTS-HANDOFF.md item 9; D-AG-18; Q-AG-13, "Yes, counts only
// (Recommended)").
//
// account_api_key_usage_day holds, per network, key and day: the bytes the
// key's clients moved, enclave seconds, model calls, compute charges, searches
// and x402 purchases with their count and amount; the purchases' settlement
// ids are read from x402_purchase. It never holds a site, a destination,
// content, a DNS query or an address, and nothing here takes one.
//
// Who writes it:
//   - bytes: the client data usage drain (network_client_data_cap_model.go),
//     for the clients a key opened (account_api_key_client), in the same
//     transaction as the client's own monthly usage, so a block counts once;
//   - purchases: the x402 grant, in its own transaction (x402_purchase_model.go);
//   - enclave seconds, model calls, charges and searches are posted by the
//     compute transaction (agent_compute_usage.go).
//
// Rows are kept 400 days, as the day rollups are (ReapApiKeyUsage).

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// How long a day row is kept.
const ApiKeyUsageRetention = 400 * 24 * time.Hour

// The longest range one usage read covers.
const ApiKeyUsageReadMaxDays = 400

// What to add to a key's day. Counts and amounts only.
type ApiKeyUsageDelta struct {
	ByteCount       ByteCount
	EnclaveSeconds  int64
	ModelCalls      int64
	ChargeNanoUsd   int64
	Searches        int64
	PurchaseCount   int64
	PurchaseNanoUsd int64
}

func (self *ApiKeyUsageDelta) empty() bool {
	return self.ByteCount == 0 && self.EnclaveSeconds == 0 && self.ModelCalls == 0 && self.ChargeNanoUsd == 0 &&
		self.Searches == 0 && self.PurchaseCount == 0 && self.PurchaseNanoUsd == 0
}

func apiKeyUsageDay(at time.Time) time.Time {
	return at.UTC().Truncate(24 * time.Hour)
}

// Adds delta to the key's day of at, in tx.
func addApiKeyUsageInTx(ctx context.Context, tx server.PgTx, networkId server.Id, apiKeyId server.Id, at time.Time, delta *ApiKeyUsageDelta) {
	if delta == nil || delta.empty() {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_api_key_usage_day (
				network_id,
				api_key_id,
				day,
				byte_count,
				enclave_seconds,
				model_calls,
				charge_nano_usd,
				searches,
				purchase_count,
				purchase_nano_usd,
				update_time
			)
			VALUES ($1, $2, $3::date, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (network_id, api_key_id, day) DO UPDATE
			SET
				byte_count = account_api_key_usage_day.byte_count + EXCLUDED.byte_count,
				enclave_seconds = account_api_key_usage_day.enclave_seconds + EXCLUDED.enclave_seconds,
				model_calls = account_api_key_usage_day.model_calls + EXCLUDED.model_calls,
				charge_nano_usd = account_api_key_usage_day.charge_nano_usd + EXCLUDED.charge_nano_usd,
				searches = account_api_key_usage_day.searches + EXCLUDED.searches,
				purchase_count = account_api_key_usage_day.purchase_count + EXCLUDED.purchase_count,
				purchase_nano_usd = account_api_key_usage_day.purchase_nano_usd + EXCLUDED.purchase_nano_usd,
				update_time = EXCLUDED.update_time
		`,
		networkId,
		apiKeyId,
		apiKeyUsageDay(at),
		int64(delta.ByteCount),
		delta.EnclaveSeconds,
		delta.ModelCalls,
		delta.ChargeNanoUsd,
		delta.Searches,
		delta.PurchaseCount,
		delta.PurchaseNanoUsd,
		server.NowUtc(),
	))
}

// Adds delta to the key's day of at: the interface through which the compute
// service and the MCP enclave report a key's enclave seconds, model calls,
// charges and searches (§51.12). Each report adds once; the caller reports a
// unit of work once, as it books its charge once.
func AddApiKeyUsage(ctx context.Context, networkId server.Id, apiKeyId server.Id, at time.Time, delta *ApiKeyUsageDelta) {
	server.Tx(ctx, func(tx server.PgTx) {
		addApiKeyUsageInTx(ctx, tx, networkId, apiKeyId, at, delta)
	})
}

// The client data usage drain's share: the bytes of the clients a key opened,
// counted to the key's day of blockStart, in the drain's own transaction, so a
// (block, shard) applied once counts once here too. A client no key opened
// adds nothing.
func addApiKeyClientBytesInTx(ctx context.Context, tx server.PgTx, blockStart time.Time, clientIds []server.Id, byteCounts []int64) {
	if len(clientIds) == 0 {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO account_api_key_usage_day (
				network_id,
				api_key_id,
				day,
				byte_count,
				update_time
			)
			SELECT
				account_api_key_client.network_id,
				account_api_key_client.api_key_id,
				$1::date,
				SUM(usage.byte_count),
				$2::timestamp
			FROM unnest($3::uuid[], $4::bigint[]) AS usage(client_id, byte_count)
			INNER JOIN account_api_key_client ON account_api_key_client.client_id = usage.client_id
			GROUP BY account_api_key_client.network_id, account_api_key_client.api_key_id
			ON CONFLICT (network_id, api_key_id, day) DO UPDATE
			SET
				byte_count = account_api_key_usage_day.byte_count + EXCLUDED.byte_count,
				update_time = EXCLUDED.update_time
		`,
		apiKeyUsageDay(blockStart),
		server.NowUtc(),
		clientIds,
		byteCounts,
	))
}

// Deletes day rows older than ApiKeyUsageRetention, at most limit at a time,
// through the day index. Returns how many it deleted.
func ReapApiKeyUsage(ctx context.Context, now time.Time, limit int) (deleted int64) {
	cutoff := apiKeyUsageDay(now.Add(-ApiKeyUsageRetention))
	server.Tx(ctx, func(tx server.PgTx) {
		// Leave payments to financial reconciliation and keep open work.
		server.RaisePgResult(tx.Exec(ctx, `
			DELETE FROM agent_spend WHERE spend_id IN (
				SELECT spend_id FROM agent_spend
				WHERE kind <> 'payment' AND state IN ('posted','refused') AND admitted_at < $1
				ORDER BY admitted_at,spend_id LIMIT $2
			)
		`, cutoff, limit))
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM account_api_key_usage_day
				WHERE (network_id, api_key_id, day) IN (
					SELECT network_id, api_key_id, day
					FROM account_api_key_usage_day
					WHERE day < $1::date
					LIMIT $2
				)
			`,
			cutoff,
			limit,
		))
		deleted = tag.RowsAffected()
	})
	return
}

// ----- the read: GET /account/usage -----

type GetApiKeyUsageArgs struct {
	// a key of the network; empty is every key the caller may see
	ApiKeyId *server.Id `json:"key,omitempty"`
	// UTC days, inclusive, as YYYY-MM-DD; from defaults to 30 days before to,
	// to defaults to today
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// One x402 purchase of the day, by its settlement id (§51.12).
type ApiKeyUsagePurchase struct {
	TransactionId string  `json:"transaction_id"`
	SkuId         string  `json:"sku_id"`
	AmountUsd     float64 `json:"amount_usd"`
}

// One key's UTC day.
type ApiKeyUsageDay struct {
	ApiKeyId      server.Id              `json:"key"`
	Day           string                 `json:"day"`
	ByteCount     ByteCount              `json:"byte_count"`
	EnclaveHours  float64                `json:"enclave_hours"`
	ModelCalls    int64                  `json:"model_calls"`
	ChargeUsd     float64                `json:"charge_usd"`
	Searches      int64                  `json:"searches"`
	PurchaseCount int64                  `json:"purchase_count"`
	PurchaseUsd   float64                `json:"purchase_usd"`
	Purchases     []*ApiKeyUsagePurchase `json:"purchases,omitempty"`
}

type GetApiKeyUsageError struct {
	Message string `json:"message"`
}

type GetApiKeyUsageResult struct {
	From  string               `json:"from,omitempty"`
	To    string               `json:"to,omitempty"`
	Days  []*ApiKeyUsageDay    `json:"days"`
	Error *GetApiKeyUsageError `json:"error,omitempty"`
}

// Parses the read's range, at now. Pure.
func apiKeyUsageRange(args *GetApiKeyUsageArgs, now time.Time) (from time.Time, to time.Time, message string) {
	to = apiKeyUsageDay(now)
	if args.To != "" {
		parsed, err := time.Parse(time.DateOnly, args.To)
		if err != nil {
			return time.Time{}, time.Time{}, "to is a UTC day, YYYY-MM-DD."
		}
		to = parsed.UTC()
	}
	from = to.AddDate(0, 0, -30)
	if args.From != "" {
		parsed, err := time.Parse(time.DateOnly, args.From)
		if err != nil {
			return time.Time{}, time.Time{}, "from is a UTC day, YYYY-MM-DD."
		}
		from = parsed.UTC()
	}
	if to.Before(from) {
		return time.Time{}, time.Time{}, "from is after to."
	}
	if to.After(from.AddDate(0, 0, ApiKeyUsageReadMaxDays-1)) {
		return time.Time{}, time.Time{}, fmt.Sprintf("A read covers at most %d days.", ApiKeyUsageReadMaxDays)
	}
	return from, to, ""
}

// The usage of the network's keys per UTC day, counts only. A caller signed in
// with a key, or with a token minted for one, sees that key's alone; the
// network signed in sees every key's (§51.12: an agent sees its own key's; an
// Owner and the roles that see charges see every key's).
func GetApiKeyUsage(args *GetApiKeyUsageArgs, clientSession *session.ClientSession) (*GetApiKeyUsageResult, error) {
	from, to, message := apiKeyUsageRange(args, server.NowUtc())
	if message != "" {
		return &GetApiKeyUsageResult{Error: &GetApiKeyUsageError{Message: message}}, nil
	}
	keyId := args.ApiKeyId
	if clientSession.ApiKeyId != nil {
		if keyId != nil && *keyId != *clientSession.ApiKeyId {
			return &GetApiKeyUsageResult{Error: &GetApiKeyUsageError{Message: "A key sees its own usage only."}}, nil
		}
		keyId = clientSession.ApiKeyId
	} else if clientSession.ApiKeyAuthenticated {
		// an api key session always carries its key's id; one without it is
		// read as no key at all
		return &GetApiKeyUsageResult{Error: &GetApiKeyUsageError{Message: "A key sees its own usage only."}}, nil
	} else if clientSession.ByJwt.ClientId != nil {
		// a device's own token is not the network: it sees no key's usage
		return &GetApiKeyUsageResult{Error: &GetApiKeyUsageError{Message: "Sign in as the network to see its keys' usage."}}, nil
	}

	networkId := clientSession.ByJwt.NetworkId
	result := &GetApiKeyUsageResult{
		From: from.Format(time.DateOnly),
		To:   to.Format(time.DateOnly),
		Days: []*ApiKeyUsageDay{},
	}
	server.Tx(clientSession.Ctx, func(tx server.PgTx) {
		result.Days = []*ApiKeyUsageDay{}
		byKeyDay := map[string]*ApiKeyUsageDay{}
		rows, err := tx.Query(
			clientSession.Ctx,
			`
				SELECT
					api_key_id,
					day,
					byte_count,
					enclave_seconds,
					model_calls,
					charge_nano_usd,
					searches,
					purchase_count,
					purchase_nano_usd
				FROM account_api_key_usage_day
				WHERE network_id = $1 AND $2::date <= day AND day <= $3::date
					AND ($4::uuid IS NULL OR api_key_id = $4)
				ORDER BY day, api_key_id
			`,
			networkId,
			from,
			to,
			keyId,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				day := &ApiKeyUsageDay{}
				var dayTime time.Time
				var byteCount, enclaveSeconds, chargeNanoUsd, purchaseNanoUsd int64
				server.Raise(rows.Scan(
					&day.ApiKeyId,
					&dayTime,
					&byteCount,
					&enclaveSeconds,
					&day.ModelCalls,
					&chargeNanoUsd,
					&day.Searches,
					&day.PurchaseCount,
					&purchaseNanoUsd,
				))
				day.Day = dayTime.UTC().Format(time.DateOnly)
				day.ByteCount = ByteCount(byteCount)
				day.EnclaveHours = float64(enclaveSeconds) / 3600
				day.ChargeUsd = NanoCentsToUsd(chargeNanoUsd)
				day.PurchaseUsd = NanoCentsToUsd(purchaseNanoUsd)
				result.Days = append(result.Days, day)
				byKeyDay[day.ApiKeyId.String()+"/"+day.Day] = day
			}
		})

		// each day's purchases by their settlement ids
		purchases, err := tx.Query(
			clientSession.Ctx,
			`
				SELECT api_key_id, purchase_time, transaction_id, sku_id, amount_nano_usd
				FROM x402_purchase
				WHERE network_id = $1 AND api_key_id IS NOT NULL
					AND $2::timestamp <= purchase_time AND purchase_time < $3::timestamp
					AND ($4::uuid IS NULL OR api_key_id = $4)
				ORDER BY purchase_time, transaction_id
			`,
			networkId,
			from,
			to.AddDate(0, 0, 1),
			keyId,
		)
		server.WithPgResult(purchases, err, func() {
			for purchases.Next() {
				var apiKeyId server.Id
				var purchaseTime time.Time
				purchase := &ApiKeyUsagePurchase{}
				var amountNanoUsd int64
				server.Raise(purchases.Scan(&apiKeyId, &purchaseTime, &purchase.TransactionId, &purchase.SkuId, &amountNanoUsd))
				purchase.AmountUsd = NanoCentsToUsd(amountNanoUsd)
				if day, ok := byKeyDay[apiKeyId.String()+"/"+purchaseTime.UTC().Format(time.DateOnly)]; ok {
					day.Purchases = append(day.Purchases, purchase)
				}
			}
		})
	})
	return result, nil
}
