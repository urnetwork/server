// The SN25 epoch reader gives the same credit with or without zero-usage
// contracts (contract_zero_usage_close.go; owner 2026-12-17, "delete on
// close"), which are deleted at their close and leave no copy in the usage
// archive (server.ProviderUsageArchiveKeepsSql).
package model

import (
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The rows of a reader's result that carry bytes, by client: the epoch's rows
// (controller st_ledger_v2_rows.go: "a row has settled bytes").
func stZeroUsageTestRowsWithBytes(usages []*StProviderUsage) map[server.Id]StProviderUsage {
	rows := map[server.Id]StProviderUsage{}
	for _, usage := range usages {
		if 0 < usage.PayoutByteCount {
			rows[usage.ClientId] = *usage
		}
	}
	return rows
}

// Pure: before and after the extender amendment, the epoch reader's rows with
// bytes and its pool are the same whether or not the epoch's zero-byte
// contracts are read, live or archived: a zero-byte snapshot adds only
// zero-byte rows of its providers, one of them a provider seen only on
// zero-byte contracts, and nothing to the pool.
func TestStEpochUsageWithBytesIsIdenticalWithoutZeroUsageContracts(t *testing.T) {
	p := ContractParticipant{ClientId: contractPayoutTestId(10), NetworkId: contractPayoutTestId(110)}
	q := ContractParticipant{ClientId: contractPayoutTestId(11), NetworkId: contractPayoutTestId(111)}
	x := ContractParticipant{ClientId: contractPayoutTestId(12), NetworkId: contractPayoutTestId(240)}
	idle := ContractParticipant{ClientId: contractPayoutTestId(13), NetworkId: contractPayoutTestId(113)}
	tlsedge := ContractParticipant{ClientId: contractPayoutTestId(5), NetworkId: contractPayoutTestId(160)}
	o2, o3 := contractPayoutTestId(102), contractPayoutTestId(103)
	origin2 := ContractParticipant{ClientId: contractPayoutTestId(201), NetworkId: o2}
	origin3 := ContractParticipant{ClientId: contractPayoutTestId(203), NetworkId: o3}

	withBytes := []stAmendedTestContract{
		{name: "c1", bytes: 3_000_000_002, origin: origin2, egress: p, hops: []ContractParticipant{q, x}, payer: &o2},
		{name: "c2", bytes: 3_000_000_001, origin: ContractParticipant{ClientId: contractPayoutTestId(202), NetworkId: o2}, egress: tlsedge, hops: []ContractParticipant{x}, payer: &o2},
		{name: "c3", bytes: 1_000_000_001, origin: origin3, egress: ContractParticipant{ClientId: contractPayoutTestId(7), NetworkId: o3}, hops: []ContractParticipant{x}, payer: &o3},
	}
	zeroUsage := []stAmendedTestContract{
		{name: "zero to a provider with bytes", origin: origin2, egress: p, payer: &o2},
		{name: "zero to a provider without bytes", origin: origin3, egress: idle, payer: &o3},
		{name: "archived zero", origin: origin2, egress: idle, payer: &o2, archived: true},
		{name: "unfunded zero", origin: origin3, egress: q},
	}

	for _, epoch := range []uint64{7, 8} {
		read := func(contracts []stAmendedTestContract) ([]*StProviderUsage, *StEpochExtenderPool) {
			reader := newStEpochAmendedUsage(epoch, stExtenderAmendmentTestPolicy(tlsedge.ClientId), map[server.Id]bool{})
			for _, c := range contracts {
				if err := stAmendedTestAdd(t, reader, c); err != nil {
					t.Fatalf("epoch %d, %s: %v", epoch, c.name, err)
				}
			}
			return reader.result()
		}
		usagesWith, poolWith := read(append(append([]stAmendedTestContract{}, withBytes...), zeroUsage...))
		usagesWithout, poolWithout := read(withBytes)

		rowsWith, rowsWithout := stZeroUsageTestRowsWithBytes(usagesWith), stZeroUsageTestRowsWithBytes(usagesWithout)
		if len(rowsWith) == 0 || len(rowsWith) != len(rowsWithout) {
			t.Fatalf("epoch %d: %d rows with bytes with the zero-usage contracts, %d without", epoch, len(rowsWith), len(rowsWithout))
		}
		for clientId, row := range rowsWithout {
			if rowsWith[clientId] != row {
				t.Fatalf("epoch %d: client %s reads %+v with the zero-usage contracts, %+v without", epoch, clientId, rowsWith[clientId], row)
			}
		}
		if stExtenderPoolTotals(poolWith) != stExtenderPoolTotals(poolWithout) || len(poolWith.ClientIdPooledBytes) != len(poolWithout.ClientIdPooledBytes) {
			t.Fatalf("epoch %d: pool %+v with the zero-usage contracts, %+v without", epoch, poolWith, poolWithout)
		}
		for clientId, pooled := range poolWithout.ClientIdPooledBytes {
			if poolWith.ClientIdPooledBytes[clientId] != pooled {
				t.Fatalf("epoch %d: client %s pooled %d with the zero-usage contracts, %d without", epoch, clientId, poolWith.ClientIdPooledBytes[clientId], pooled)
			}
		}
		// what the zero-usage contracts add is zero-byte rows only, here the
		// provider seen on nothing else
		if len(usagesWith) != len(usagesWithout)+1 {
			t.Fatalf("epoch %d: %d usages with the zero-usage contracts, %d without", epoch, len(usagesWith), len(usagesWithout))
		}
		for _, usage := range usagesWith {
			if _, ok := rowsWith[usage.ClientId]; !ok && (usage.ClientId != idle.ClientId || usage.PayoutByteCount != 0) {
				t.Fatalf("epoch %d: the zero-usage contracts added %+v", epoch, usage)
			}
		}
	}
}
