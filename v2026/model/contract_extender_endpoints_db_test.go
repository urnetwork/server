package model

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The clients, extenders and connections of the comparison, generated so that
// every rule of the insert decides some contract: an extender's own network,
// a public provider, a revoked extender, and one reached over webrtc alone by
// a client with and without a connection elsewhere, its own or its source
// client's.
type contractExtenderEndpointFixture struct {
	networkIds []server.Id
	clientIds  []server.Id
	// each client's network
	clientNetworkIds map[server.Id]server.Id
}

func newContractExtenderEndpointFixture(t testing.TB, ctx context.Context, random *rand.Rand) contractExtenderEndpointFixture {
	t.Helper()
	fixture := contractExtenderEndpointFixture{clientNetworkIds: map[server.Id]server.Id{}}
	for range 6 {
		fixture.networkIds = append(fixture.networkIds, server.NewId())
	}
	extenderIds := []server.Id{}
	for index := range 12 {
		address := testExtenderCacheAddress(fmt.Sprintf("192.0.2.%d", 10+index), index%6 != 5)
		address.Carriers = [][]string{
			{connect.ExtenderCarrierTcp},
			{connect.ExtenderCarrierWebRtc},
			{connect.ExtenderCarrierWebRtc, connect.ExtenderCarrierTcp},
		}[index%3]
		extender := &NetworkExtender{
			ExtenderId: server.NewId(), NetworkId: fixture.networkIds[index%4], ClientId: server.NewId(),
			PublicKey: fmt.Appendf(nil, "endpoint-extender-%d", index), CreateTime: server.NowUtc(),
			TcpPort: 443, UdpPort: 443, DnsPort: 53, DnsTld: connect.DefaultExtenderDnsTld, CountryCode: "US",
			Active: index%5 != 4,
		}
		Testing_CreateNetworkExtender(ctx, extender, []*NetworkExtenderAddress{address})
		extenderIds = append(extenderIds, extender.ExtenderId)
	}
	for range 40 {
		clientId := server.NewId()
		fixture.clientIds = append(fixture.clientIds, clientId)
		fixture.clientNetworkIds[clientId] = fixture.networkIds[random.IntN(len(fixture.networkIds))]
	}
	insertContractLifecycleTestClients(t, ctx, fixture.clientNetworkIds)
	server.Tx(ctx, func(tx server.PgTx) {
		for _, clientId := range fixture.clientIds {
			if random.IntN(3) == 0 {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`,
					clientId, fixture.clientIds[random.IntN(len(fixture.clientIds))]))
			}
			if random.IntN(5) == 0 {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provide_key (client_id, provide_mode, secret_key) VALUES ($1, $2, 'secret')`,
					clientId, ProvideModePublic))
			}
			for range random.IntN(4) {
				var extenderId *server.Id
				if random.IntN(3) != 0 {
					extenderId = &extenderIds[random.IntN(len(extenderIds))]
				}
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_client_connection (client_id, connection_id, connected, connect_time, connection_host, connection_service, connection_block, extender_id)
					VALUES ($1, $2, $3, $4, 'connect.example', 'connect', 'test', $5)
				`, clientId, server.NewId(), random.IntN(4) != 0, server.NowUtc(), extenderId))
			}
		}
	})
	return fixture
}

// The contract's party rows with their times, in the open transaction.
func contractExtenderRowsInTx(ctx context.Context, tx server.PgTx, contractId server.Id) (rows []string) {
	result, err := tx.Query(ctx, `
		SELECT concat_ws(' ', extender_id, party, client_id, network_id, create_time)
		FROM contract_extender
		WHERE contract_id = $1
		ORDER BY extender_id, party
	`, contractId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var row string
			server.Raise(result.Scan(&row))
			rows = append(rows, row)
		}
	})
	return
}

// For generated clients, extenders and connections, the endpoint read and its
// insert write the rows the one statement writes, for every contract; the read
// finds no endpoint only where that statement writes nothing. The read also
// holds fewer relation locks than the insert it saves.
func TestContractExtenderEndpointInsertWritesTheRowsOfTheOneStatement(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		// a fixed seed, so a failing contract is generated again on a rerun
		random := rand.New(rand.NewPCG(20261222, 5))
		fixture := newContractExtenderEndpointFixture(t, ctx, random)
		conn := acquireContractLifecycleTestConnection(t, ctx)
		defer conn.Release()

		skipped, refused, written := 0, 0, 0
		for index := range 400 {
			sourceId := fixture.clientIds[random.IntN(len(fixture.clientIds))]
			destinationId := fixture.clientIds[random.IntN(len(fixture.clientIds))]
			contractId := server.NewId()
			server.RaisePgResult(conn.Exec(ctx, `
				INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id, transfer_byte_count, create_time)
				VALUES ($1, $2, $3, $4, $5, 1024, clock_timestamp() AT TIME ZONE 'UTC')
			`, contractId, fixture.clientNetworkIds[sourceId], sourceId, fixture.clientNetworkIds[destinationId], destinationId))

			rolledBack := func(write func(tx server.PgTx)) (rows []string) {
				tx, err := conn.Begin(ctx)
				server.Raise(err)
				defer tx.Rollback(context.WithoutCancel(ctx))
				write(tx)
				return contractExtenderRowsInTx(ctx, tx, contractId)
			}
			want := rolledBack(func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, renderContractIdDays(contractExtenderInsertSql, contractId),
					contractId, sourceId, destinationId, ContractPartySource, ContractPartyDestination))
			})
			var endpoints *contractExtenderEndpoints
			got := rolledBack(func(tx server.PgTx) {
				endpoints = readContractExtenderEndpointsInTx(ctx, tx, sourceId, destinationId)
				endpoints.insertInTx(ctx, tx, contractId)
			})
			if !slices.Equal(got, want) {
				t.Fatalf("contract %d has the parties\n%v\nthe one statement writes\n%v", index, got, want)
			}
			switch {
			case len(endpoints.extenderIds) == 0:
				skipped += 1
			case len(want) == 0:
				refused += 1
			default:
				written += 1
			}
		}
		if skipped < 20 || refused < 20 || written < 20 {
			t.Fatalf("of 400 contracts %d had no endpoint, %d had one that is no party and %d had parties; the fixture no longer compares each", skipped, refused, written)
		}
		t.Logf("of 400 contracts %d had no endpoint, %d had one that is no party and %d had parties", skipped, refused, written)

		held := func(sql string, args ...any) int {
			tx, err := conn.Begin(ctx)
			server.Raise(err)
			defer tx.Rollback(context.WithoutCancel(ctx))
			server.RaisePgResult(tx.Exec(ctx, sql, args...))
			return len(contractIdDayHeldRelations(t, ctx, tx))
		}
		contractId, clientId := server.NewId(), server.NewId()
		insertLocks := held(renderContractIdDays(contractExtenderInsertSql, contractId), contractId, clientId, clientId, ContractPartySource, ContractPartyDestination)
		readLocks := held(contractExtenderEndpointsReadSql, clientId, clientId, ContractPartySource, ContractPartyDestination)
		t.Logf("the insert holds %d relation locks, the read %d", insertLocks, readLocks)
		if insertLocks <= readLocks {
			t.Fatalf("the read holds %d relation locks, the insert it saves %d", readLocks, insertLocks)
		}
	})
}

// A connection that closes after the endpoints were read still makes its
// extender a party, as when one statement read and wrote.
func TestContractExtenderEndpointKeepsAConnectionThatCloses(t *testing.T) {
	useSyntheticIpDb(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		extender := testContractExtender(ctx, "closing", server.NewId(), server.NewId(), "192.0.2.10")
		sourceNetworkId, sourceId, destinationNetworkId, destinationId := testContractEndpoints(ctx)
		testConnectFrom(t, ctx, sourceId, "192.0.2.10")
		contractId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO transfer_contract (contract_id, source_network_id, source_id, destination_network_id, destination_id, transfer_byte_count, create_time)
				VALUES ($1, $2, $3, $4, $5, 1024, $6)
			`, contractId, sourceNetworkId, sourceId, destinationNetworkId, destinationId, server.NowUtc()))
			endpoints := readContractExtenderEndpointsInTx(ctx, tx, sourceId, destinationId)
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client_connection SET connected = false WHERE client_id = $1`, sourceId))
			endpoints.insertInTx(ctx, tx, contractId)
		})
		assertContractExtenderParties(t, ctx, "a closed connection", contractId, []testContractExtenderParty{{
			extenderId: extender.ExtenderId, party: ContractPartySource, clientId: extender.ClientId, networkId: extender.NetworkId,
		}})
	})
}
