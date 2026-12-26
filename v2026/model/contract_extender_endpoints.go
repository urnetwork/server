package model

// A contract's extender parties are the extenders its two endpoints are
// connected through (contractExtenderInsertSql). Nearly every contract has
// none, and its insert then ran only to write nothing. A creation now asks for
// the endpoints in the insert's place, in the same round trip and by one index
// read a side, and sends the insert only when there are any, for exactly the
// endpoints that read returned. A connection that closes between the two
// statements therefore still makes its extender a party, as it did when one
// statement read and wrote.

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// The extenders each endpoint's open connections came through, a row per
// extender and side, from the parameters given.
func contractExtenderEndpointsSql(sourceId string, destinationId string, sourceParty string, destinationParty string) string {
	return fmt.Sprintf(`
		SELECT DISTINCT extender_id, %[3]s::varchar AS party, client_id
		FROM network_client_connection
		WHERE
			client_id = %[1]s AND
			connected AND
			extender_id IS NOT NULL

		UNION ALL

		SELECT DISTINCT extender_id, %[4]s::varchar AS party, client_id
		FROM network_client_connection
		WHERE
			client_id = %[2]s AND
			connected AND
			extender_id IS NOT NULL
	`, sourceId, destinationId, sourceParty, destinationParty)
}

var (
	// $1 source client, $2 destination client, $3 source party, $4 destination
	// party.
	contractExtenderEndpointsReadSql = contractExtenderEndpointsSql("$1", "$2", "$3", "$4")

	// $1 contract, $2 extenders, $3 parties, $4 clients, $5 source party.
	contractExtenderGivenInsertSql = contractExtenderInsertFromSql(`
		SELECT extender_id, party, client_id
		FROM unnest($2::uuid[], $3::varchar[], $4::uuid[]) AS given(extender_id, party, client_id)
	`, "$5")
)

// The endpoints a creation read, by index. nil has none.
type contractExtenderEndpoints struct {
	extenderIds []server.Id
	parties     []ContractParty
	clientIds   []server.Id
}

func (self *contractExtenderEndpoints) add(rows pgx.Rows) error {
	for rows.Next() {
		var extenderId, clientId server.Id
		var party ContractParty
		if err := rows.Scan(&extenderId, &party, &clientId); err != nil {
			return err
		}
		self.extenderIds = append(self.extenderIds, extenderId)
		self.parties = append(self.parties, party)
		self.clientIds = append(self.clientIds, clientId)
	}
	return rows.Err()
}

// Queues the read; the endpoints are there once the batch is closed.
func queueContractExtenderEndpoints(batch server.PgBatch, sourceId server.Id, destinationId server.Id) *contractExtenderEndpoints {
	endpoints := &contractExtenderEndpoints{}
	batch.Queue(contractExtenderEndpointsReadSql, sourceId, destinationId, ContractPartySource, ContractPartyDestination).Query(endpoints.add)
	return endpoints
}

func readContractExtenderEndpointsInTx(ctx context.Context, tx server.PgTx, sourceId server.Id, destinationId server.Id) *contractExtenderEndpoints {
	endpoints := &contractExtenderEndpoints{}
	rows, err := tx.Query(ctx, contractExtenderEndpointsReadSql, sourceId, destinationId, ContractPartySource, ContractPartyDestination)
	server.WithPgResult(rows, err, func() {
		server.Raise(endpoints.add(rows))
	})
	return endpoints
}

// Writes the contract's party rows for the endpoints, in the transaction that
// inserted the contract.
func (self *contractExtenderEndpoints) insertInTx(ctx context.Context, tx server.PgTx, contractId server.Id) {
	if self == nil || len(self.extenderIds) == 0 {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		renderContractIdDays(contractExtenderGivenInsertSql, contractId),
		contractId,
		self.extenderIds,
		self.parties,
		self.clientIds,
		ContractPartySource,
	))
}
