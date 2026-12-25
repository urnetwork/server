package model

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Root cause: every contract creation sent the insert of the contract's
// extender parties, and for nearly every contract it wrote nothing. Now a
// creation between clients no extender carries sends none, by any path; and
// one with a client on an extender still writes its row, with one insert.
// Before the change this failed for each path with "1 extender inserts for a
// contract without an extender, want 0".
func TestContractCreationInsertsExtendersOnlyWhenThereAreAny(t *testing.T) {
	useSyntheticIpDb(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		trace, closeTrace := traceSettlementRoundTrips(t, ctx)
		defer closeTrace()
		traced := trace.mark(ctx)
		extender := testContractExtender(ctx, "relay", server.NewId(), server.NewId(), "192.0.2.10")

		paths := []struct {
			name   string
			create func(ctx context.Context, parties *settlementTestParties) server.Id
		}{
			{"redis admission", func(ctx context.Context, parties *settlementTestParties) server.Id {
				return parties.nativeContract(t, ctx, Mib)
			}},
			{"legacy admission", func(ctx context.Context, parties *settlementTestParties) server.Id {
				return parties.legacyContract(t, ctx, Mib)
			}},
			{"no escrow", func(ctx context.Context, parties *settlementTestParties) server.Id {
				contractId, err := CreateContractNoEscrow(ctx, parties.sourceNetworkId, parties.sourceId, parties.destinationNetworkId, parties.destinationId, Mib)
				server.Raise(err)
				return contractId
			}},
			{"zero escrow", func(ctx context.Context, parties *settlementTestParties) server.Id {
				escrow, err := CreateZeroEscrowContract(ctx, parties.sourceNetworkId, parties.sourceId, parties.destinationNetworkId, parties.destinationId, Mib)
				server.Raise(err)
				return escrow.ContractId
			}},
		}
		for _, path := range paths {
			for _, carried := range []bool{false, true} {
				parties := newSettlementTestParties(t, ctx, 64*Mib)
				want := []testContractExtenderParty{}
				wantInserts := 0
				description := "a contract without an extender"
				if carried {
					testConnectFrom(t, ctx, parties.destinationId, "192.0.2.10")
					want = append(want, testContractExtenderParty{
						extenderId: extender.ExtenderId, party: ContractPartyDestination,
						clientId: extender.ClientId, networkId: extender.NetworkId,
					})
					wantInserts = 1
					description = "a contract with an extender"
				}
				trace.take()
				contractId := path.create(traced, parties)
				inserts := 0
				for _, statement := range settlementStatementsOf(trace.take()) {
					if strings.Contains(statement.sql, "INSERT INTO contract_extender") {
						inserts += 1
					}
				}
				if inserts != wantInserts {
					t.Errorf("%s: %d extender inserts for %s, want %d", path.name, inserts, description, wantInserts)
				}
				assertContractExtenderParties(t, ctx, path.name, contractId, want)
			}
		}
	})
}
