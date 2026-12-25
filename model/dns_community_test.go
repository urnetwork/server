//go:build sidecar_pending

package model

// Community's published hosts and zone records without grants on Postgres and Redis (owner decision 816; D-DNS-13,
// §12.7, D-ABUSE-9, D-TLS-16's published names): a Community network's * and @ carry A and AAAA while it holds
// network_verified, written at the refresh that reconciles _mta-sts and taken away when it ends, by its zone's first
// write and by the hourly pass when no writer moved them, with no grant behind them, a suspended zone's flags waiting
// with its rows for the lift; a downgrade's grace stays grant-driven from its frozen projection, a compute plan's network
// with no log keeps the hosted reading, and with Community's rules off nothing changes. §21's published names, and so the abuse
// scan's, take a Community network's hosts from its live tls/ registrations in sockets' listing, every one open, under
// each of its labels; a grace lists its grants and its registrations both; Pro and Team list their grants alone. No
// sleeps: leases end on a fake clock.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
)

// Community's rules on at api, for the rest of the test.
func testDnsCommunityOn() (restore func()) {
	return Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})
}

// A network_acl_head row for the network, as api's append path leaves it: a network with a log.
func testDnsCommunityHead(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_acl_head (network_id, version, chain) VALUES ($1, 1, $2)`,
			networkId,
			make([]byte, 32),
		))
	})
}

// A compute plan of the network, which hosts its store, and its Pro balance, in its window now.
func testDnsCommunityPro(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateActive)
	now := server.NowUtc()
	AddTransferBalance(ctx, &TransferBalance{
		NetworkId:             networkId,
		StartTime:             now.Add(-time.Hour),
		EndTime:               now.Add(30 * 24 * time.Hour),
		StartBalanceByteCount: 1024,
		BalanceByteCount:      1024,
		Pro:                   true,
	})
}

// keys in owner then type order, a copy row's (QD-1190) left out.
func testDnsCommunityKeys(keys []dnsservice.DnsRecordKey) []dnsservice.DnsRecordKey {
	kept := []dnsservice.DnsRecordKey{}
	for _, key := range keys {
		if key.Type != dnsservice.DnsCopyType {
			kept = append(kept, key)
		}
	}
	slices.SortFunc(kept, func(a dnsservice.DnsRecordKey, b dnsservice.DnsRecordKey) int {
		return cmp.Or(cmp.Compare(a.Owner, b.Owner), cmp.Compare(a.Type, b.Type))
	})
	return kept
}

// A journal row's upserts as keys, a copy row's left out.
func testDnsCommunityUpsertKeys(row dnsservice.DnsJournalRow) []dnsservice.DnsRecordKey {
	keys := []dnsservice.DnsRecordKey{}
	for _, set := range row.Upserts {
		keys = append(keys, set.Key())
	}
	return testDnsCommunityKeys(keys)
}

// * and @ of apex, A and AAAA each, and any more keys, in owner then type order.
func testDnsCommunityEdgeKeys(apex string, more ...dnsservice.DnsRecordKey) []dnsservice.DnsRecordKey {
	keys := slices.Clone(more)
	for _, owner := range []string{apex, "*." + apex} {
		keys = append(keys, dnsservice.DnsRecordKey{Owner: owner, Type: dns.TypeA}, dnsservice.DnsRecordKey{Owner: owner, Type: dns.TypeAAAA})
	}
	return testDnsCommunityKeys(keys)
}

// Whether the zone's flags are wildcard and apex, nil for no zone failing.
func testDnsCommunityRequireFlags(t testing.TB, ctx context.Context, root string, networkId server.Id, wildcard bool, apex bool) {
	t.Helper()
	state := testDnsEdgeState(ctx, root, networkId)
	if state == nil || state.EdgeWildcard != wildcard || state.EdgeApex != apex {
		t.Fatalf("the zone reads %+v, want * %t and @ %t", state, wildcard, apex)
	}
}

// The refresh that verifies a Community network writes * and @, A and AAAA each, in one journal row with nothing
// else, and serves them; a refresh with nothing changed, a write of its zone and api's sync, which sees no grant on
// Community, write nothing; mail on publishes _mta-sts beside them; and the refresh that finds the verification gone
// takes both away with _mta-sts in one row, the zone's mail standing.
func TestDnsCommunityEdgeRecordsFollowVerification(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		networkId, adminUserId, apex := testDnsUnverifiedNetwork(t, ctx, root)

		// unverified, the zone's first set holds neither, and a refresh writes nothing
		testDnsCommunityRequireFlags(t, ctx, root, networkId, false, false)
		served := testDnsSnapshotRows(t, ctx, root)
		testDnsEdgeServed(t, served, "*."+apex, false)
		testDnsEdgeServed(t, served, apex, false)
		serial := testDnsSerialNow(t, ctx, root)
		if UpdateNetworkVerified(ctx, networkId) {
			t.Fatal("verified with no sign-in")
		}
		requireDnsSerial(t, ctx, root, serial)

		testAddPasswordAuth(t, ctx, adminUserId, UserAuthTypeEmail, true)
		// until a refresh or a write, the zone stands
		testDnsCommunityRequireFlags(t, ctx, root, networkId, false, false)
		if !UpdateNetworkVerified(ctx, networkId) {
			t.Fatal("a verified email did not verify")
		}
		journal := testDnsJournal(t, ctx, root, serial)
		if len(journal) != 1 || !slices.Equal(testDnsCommunityUpsertKeys(journal[0]), testDnsCommunityEdgeKeys(apex)) ||
			len(testDnsCommunityKeys(journal[0].Deletes)) != 0 {
			t.Fatalf("the verifying refresh wrote %+v", journal)
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)
		served = testDnsSnapshotRows(t, ctx, root)
		testDnsEdgeServed(t, served, "*."+apex, true)
		testDnsEdgeServed(t, served, apex, true)

		serial = testDnsSerialNow(t, ctx, root)
		if !UpdateNetworkVerified(ctx, networkId) {
			t.Fatal("a second refresh unverified the network")
		}
		if result, err := EnsureNetworkZone(ctx, networkId, root); err != nil || result != nil {
			t.Fatalf("a write of the zone with nothing changed wrote %+v, %v", result, err)
		}
		if result, err := SyncDnsEdgeRecords(ctx, networkId, root, DnsEdgeGrants{}); err != nil || result != nil {
			t.Fatalf("a sync of no grants wrote %+v, %v", result, err)
		}
		requireDnsSerial(t, ctx, root, serial)
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)

		if _, err := DnsSetMailRecords(ctx, networkId, root, true); err != nil {
			t.Fatal(err)
		}
		if rows := testDnsMtaStsRows(t, ctx, root, networkId); len(rows) != 1 {
			t.Fatalf("a verified network's mail on publishes _mta-sts %v", rows)
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)

		serial = testDnsSerialNow(t, ctx, root)
		testDnsSetPasswordAuthVerified(t, ctx, adminUserId, false)
		if UpdateNetworkVerified(ctx, networkId) {
			t.Fatal("verified once its sign-in was not")
		}
		mtaStsKey := dnsservice.DnsRecordKey{Owner: dnsMtaStsLabel + "." + apex, Type: dns.TypeTXT}
		journal = testDnsJournal(t, ctx, root, serial)
		if len(journal) != 1 || !slices.Equal(testDnsCommunityKeys(journal[0].Deletes), testDnsCommunityEdgeKeys(apex, mtaStsKey)) ||
			len(testDnsCommunityUpsertKeys(journal[0])) != 0 {
			t.Fatalf("the refresh that unverified the network wrote %+v", journal)
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, false, false)
		served = testDnsSnapshotRows(t, ctx, root)
		testDnsEdgeServed(t, served, "*."+apex, false)
		testDnsEdgeServed(t, served, apex, false)
		if _, ok := served[dnsservice.DnsRecordKey{Owner: apex, Type: dns.TypeMX}]; !ok {
			t.Error("the zone's mail went with its edge records")
		}
	})
}

// A verified Community network's zone carries * and @ from its first write, the label's draw, in the draw's own
// journal row: no refresh need come first.
func TestDnsCommunityEdgeRecordsAtTheZonesFirstWrite(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		networkId, adminUserId := testVerifiedNetwork(t, ctx, server.NowUtc())
		testAddPasswordAuth(t, ctx, adminUserId, UserAuthTypeEmail, true)
		serial := testDnsSerialNow(t, ctx, root)
		label, err := EnsureNetworkLabel(ctx, networkId, root)
		if err != nil {
			t.Fatal(err)
		}
		apex := label + "." + root
		journal := testDnsJournal(t, ctx, root, serial)
		if len(journal) != 1 {
			t.Fatalf("the draw wrote %d journal rows", len(journal))
		}
		upserts := testDnsCommunityUpsertKeys(journal[0])
		for _, key := range testDnsCommunityEdgeKeys(apex) {
			if !slices.Contains(upserts, key) {
				t.Errorf("the draw's row holds no %s %s", key.Owner, dns.TypeToString[key.Type])
			}
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)
		served := testDnsSnapshotRows(t, ctx, root)
		testDnsEdgeServed(t, served, "*."+apex, true)
		testDnsEdgeServed(t, served, apex, true)
	})
}

// Only Community's zones follow the verification: with Community's rules off, in a downgrade's grace (a free network
// whose head row stands) and on a compute plan's network with no log, before its base 1, a verified network's zone
// gets neither record at its first write, its refresh or a write, as on Pro and Team, where only grants set them.
func TestDnsCommunityEdgeRecordsOnlyOnCommunity(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		root := testDnsRoot(t, ctx)
		for _, c := range []struct {
			name      string
			community bool
			head      bool
			pro       bool
		}{
			{name: "Community's rules off", community: false},
			{name: "a downgrade's grace", community: true, head: true},
			{name: "a compute plan before its base 1", community: true, pro: true},
			{name: "a paid network with a log", community: true, head: true, pro: true},
		} {
			func() {
				defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: c.community})()
				networkId, adminUserId := testVerifiedNetwork(t, ctx, server.NowUtc())
				if c.head {
					testDnsCommunityHead(ctx, networkId)
				}
				if c.pro {
					testDnsCommunityPro(t, ctx, networkId)
				}
				testAddPasswordAuth(t, ctx, adminUserId, UserAuthTypeEmail, true)
				label, err := EnsureNetworkLabel(ctx, networkId, root)
				if err != nil {
					t.Fatal(err)
				}
				apex := label + "." + root
				serial := testDnsSerialNow(t, ctx, root)
				if !UpdateNetworkVerified(ctx, networkId) {
					t.Fatalf("%s: a verified email did not verify", c.name)
				}
				if result, err := EnsureNetworkZone(ctx, networkId, root); err != nil || result != nil {
					t.Fatalf("%s: a write of the zone wrote %+v, %v", c.name, result, err)
				}
				requireDnsSerial(t, ctx, root, serial)
				testDnsCommunityRequireFlags(t, ctx, root, networkId, false, false)
				served := testDnsSnapshotRows(t, ctx, root)
				testDnsEdgeServed(t, served, "*."+apex, false)
				testDnsEdgeServed(t, served, apex, false)
			}()
		}
	})
}

// The hourly pass walks Community's zones beside the networks with a log, in one id order across runs: it writes *
// and @ where a verification came or went with no refresh, and where a grace ended, leaves a zone that follows, a
// paid network with no log and a grace's grant-driven flags as the frozen projection gives them, makes no zone, and
// asks the published-state source only for a network with a log; a second pass writes nothing; and with Community's
// rules off it reads the networks with a log alone.
func TestDnsCommunityEdgeRecordsHourlyReconcile(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		defer Testing_SetDnsUserRoot(strings.TrimSuffix(root, "."))()
		now := server.NowUtc()

		// verified with no refresh since
		gains, gainsAdmin, _ := testDnsUnverifiedNetwork(t, ctx, root)
		testAddPasswordAuth(t, ctx, gainsAdmin, UserAuthTypeEmail, true)
		// verified and refreshed, then its sign-in unverified with no refresh
		loses, losesAdmin, _ := testDnsUnverifiedNetwork(t, ctx, root)
		testAddPasswordAuth(t, ctx, losesAdmin, UserAuthTypeEmail, true)
		UpdateNetworkVerified(ctx, loses)
		testDnsSetPasswordAuthVerified(t, ctx, losesAdmin, false)
		// verified and refreshed
		holds, holdsAdmin, _ := testDnsUnverifiedNetwork(t, ctx, root)
		testAddPasswordAuth(t, ctx, holdsAdmin, UserAuthTypeEmail, true)
		UpdateNetworkVerified(ctx, holds)
		// in a grace, verified, its frozen projection publishing web alone
		grace, graceAdmin := testVerifiedNetwork(t, ctx, now)
		testDnsCommunityHead(ctx, grace)
		if _, err := EnsureNetworkLabel(ctx, grace, root); err != nil {
			t.Fatal(err)
		}
		testAddPasswordAuth(t, ctx, graceAdmin, UserAuthTypeEmail, true)
		UpdateNetworkVerified(ctx, grace)
		// paid with no log, verified
		paid, paidAdmin := testVerifiedNetwork(t, ctx, now)
		testDnsCommunityPro(t, ctx, paid)
		if _, err := EnsureNetworkLabel(ctx, paid, root); err != nil {
			t.Fatal(err)
		}
		testAddPasswordAuth(t, ctx, paidAdmin, UserAuthTypeEmail, true)
		UpdateNetworkVerified(ctx, paid)
		// verified in a grace that then ended, its head row gone
		ended, endedAdmin := testVerifiedNetwork(t, ctx, now)
		testDnsCommunityHead(ctx, ended)
		if _, err := EnsureNetworkLabel(ctx, ended, root); err != nil {
			t.Fatal(err)
		}
		testAddPasswordAuth(t, ctx, endedAdmin, UserAuthTypeEmail, true)
		UpdateNetworkVerified(ctx, ended)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, ended))
		})
		// verified with no zone
		none, noneAdmin := testVerifiedNetwork(t, ctx, now)
		testAddPasswordAuth(t, ctx, noneAdmin, UserAuthTypeEmail, true)

		before := map[server.Id][2]bool{
			gains: {false, false},
			loses: {true, true},
			holds: {true, true},
			grace: {false, false},
			paid:  {false, false},
			ended: {false, false},
		}
		for networkId, flags := range before {
			testDnsCommunityRequireFlags(t, ctx, root, networkId, flags[0], flags[1])
		}

		asked := []server.Id{}
		defer SetDnsEdgePublishedSource(func(ctx context.Context, networkId server.Id, sourceNow time.Time) (*DnsEdgePublished, error) {
			asked = append(asked, networkId)
			if networkId == grace {
				return &DnsEdgePublished{Names: []*sidecar.AclPublishedName{{Host: "web", Port: 443}}}, nil
			}
			return &DnsEdgePublished{}, nil
		})()

		walked := []server.Id{gains, loses, holds, grace, paid, ended}
		slices.SortFunc(walked, func(a server.Id, b server.Id) int {
			return bytes.Compare(a[:], b[:])
		})
		// in runs of two networks, each resuming where the last stopped
		settings := &DnsEdgeRecordsReconcileSettings{NetworkBatchCount: 1, RunNetworkMaxCount: 2}
		var after *server.Id
		total := &DnsEdgeRecordsReconcileResult{}
		stops := []server.Id{}
		for runCount := 0; ; runCount += 1 {
			if len(walked) < runCount {
				t.Fatalf("the pass never ended, at %v", after)
			}
			result, err := ReconcileDnsEdgeRecords(ctx, now, after, settings)
			if err != nil {
				t.Fatal(err)
			}
			if settings.RunNetworkMaxCount < result.NetworkCount {
				t.Fatalf("a run read %d networks", result.NetworkCount)
			}
			total.NetworkCount += result.NetworkCount
			total.WriteCount += result.WriteCount
			total.WaitingCount += result.WaitingCount
			total.FailedCount += result.FailedCount
			if result.AfterNetworkId == nil {
				break
			}
			stops = append(stops, *result.AfterNetworkId)
			after = result.AfterNetworkId
		}
		if total.NetworkCount != len(walked) || total.WriteCount != 4 || total.WaitingCount != 0 || total.FailedCount != 0 {
			t.Errorf("the pass did %+v", total)
		}
		if want := []server.Id{walked[1], walked[3], walked[5]}; !slices.Equal(stops, want) {
			t.Errorf("the runs stopped at %v, want %v", stops, want)
		}
		if !slices.Equal(asked, []server.Id{grace}) {
			t.Errorf("the source was asked for %v, want the network with a log alone", asked)
		}
		want := map[server.Id][2]bool{
			gains: {true, true},
			loses: {false, false},
			holds: {true, true},
			grace: {true, false},
			paid:  {false, false},
			ended: {true, true},
		}
		served := testDnsSnapshotRows(t, ctx, root)
		for networkId, flags := range want {
			testDnsCommunityRequireFlags(t, ctx, root, networkId, flags[0], flags[1])
			apex := GetNetworkLabel(ctx, networkId, root) + "." + root
			testDnsEdgeServed(t, served, "*."+apex, flags[0])
			testDnsEdgeServed(t, served, apex, flags[1])
		}
		if label := GetNetworkLabel(ctx, none, root); label != "" || testDnsEdgeState(ctx, root, none) != nil {
			t.Fatalf("the pass drew label %q and zone %+v for a network with none", label, testDnsEdgeState(ctx, root, none))
		}

		// a second pass finds every zone following, and writes nothing
		serial := testDnsRootSerial(t, ctx, root)
		result, err := ReconcileDnsEdgeRecords(ctx, now, nil, DefaultDnsEdgeRecordsReconcileSettings())
		if err != nil || result.NetworkCount != len(walked) || result.WriteCount != 0 || result.AfterNetworkId != nil {
			t.Fatalf("a second pass did %+v, %v", result, err)
		}
		requireDnsSerial(t, ctx, root, serial)

		// with Community's rules off the pass reads the networks with a log alone, and a Community zone stands
		testDnsSetPasswordAuthVerified(t, ctx, gainsAdmin, false)
		restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: false})
		result, err = ReconcileDnsEdgeRecords(ctx, now, nil, DefaultDnsEdgeRecordsReconcileSettings())
		restore()
		if err != nil || result.NetworkCount != 1 || result.WriteCount != 0 {
			t.Fatalf("a pass with Community's rules off did %+v, %v", result, err)
		}
		requireDnsSerial(t, ctx, root, serial)
		testDnsCommunityRequireFlags(t, ctx, root, gains, true, true)

		// back on, the pass takes them away
		result, err = ReconcileDnsEdgeRecords(ctx, now, nil, DefaultDnsEdgeRecordsReconcileSettings())
		if err != nil || result.WriteCount != 1 {
			t.Fatalf("the pass after the verification went did %+v, %v", result, err)
		}
		testDnsCommunityRequireFlags(t, ctx, root, gains, false, false)
	})
}

// A Pro network whose own store took its log over keeps the head of api's stopped copy, whose projection is its past: the
// hourly pass writes its * and @ from its verification as Community's, and asks the source for none of its grants. One
// on a compute plan, its log still to come back, follows its grants.
func TestDnsCommunityEdgeRecordsHourlyReconcileBesideAStoppedLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		defer Testing_SetDnsUserRoot(strings.TrimSuffix(root, "."))()
		now := server.NowUtc()
		network := func(hosted bool, grants DnsEdgeGrants) (server.Id, server.Id) {
			networkId, adminUserId := testVerifiedNetwork(t, ctx, now)
			testDnsCommunityHead(ctx, networkId)
			if hosted {
				testDnsCommunityPro(t, ctx, networkId)
			} else {
				testNetworkLogLocalPro(ctx, networkId, now.Add(-time.Hour), now.Add(30*24*time.Hour))
			}
			if _, err := EnsureNetworkLabel(ctx, networkId, root); err != nil {
				t.Fatal(err)
			}
			if _, err := SyncDnsEdgeRecords(ctx, networkId, root, grants); err != nil {
				t.Fatal(err)
			}
			return networkId, adminUserId
		}
		// verified, and publishing nothing while its log was api's
		gains, gainsAdmin := network(false, DnsEdgeGrants{})
		testAddPasswordAuth(t, ctx, gainsAdmin, UserAuthTypeEmail, true)
		UpdateNetworkVerified(ctx, gains)
		// unverified, and publishing web and its apex while its log was api's
		loses, _ := network(false, DnsEdgeGrants{Wildcard: true, Apex: true})
		// on a compute plan since, verified, its log still to come back
		waits, waitsAdmin := network(true, DnsEdgeGrants{})
		testAddPasswordAuth(t, ctx, waitsAdmin, UserAuthTypeEmail, true)
		UpdateNetworkVerified(ctx, waits)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, networkId := range []server.Id{gains, loses, waits} {
				recordConfigLogHandbackInTx(ctx, tx, networkId)
			}
		})
		testDnsCommunityRequireFlags(t, ctx, root, gains, false, false)
		testDnsCommunityRequireFlags(t, ctx, root, loses, true, true)
		testDnsCommunityRequireFlags(t, ctx, root, waits, false, false)

		names := map[server.Id][]*sidecar.AclPublishedName{
			loses: {{Host: "web", Port: 443}, {Host: "@", Port: 443}},
			waits: {{Host: "web", Port: 443}},
		}
		asked := []server.Id{}
		defer SetDnsEdgePublishedSource(func(ctx context.Context, networkId server.Id, sourceNow time.Time) (*DnsEdgePublished, error) {
			asked = append(asked, networkId)
			return &DnsEdgePublished{Names: names[networkId]}, nil
		})()
		for _, writes := range []int{3, 0} {
			asked = nil
			result, err := ReconcileDnsEdgeRecords(ctx, now, nil, DefaultDnsEdgeRecordsReconcileSettings())
			if err != nil || result.NetworkCount != 3 || result.WriteCount != writes || result.WaitingCount != 0 || result.FailedCount != 0 {
				t.Errorf("the pass did %+v, %v, want %d writes", result, err, writes)
			}
			if !slices.Equal(asked, []server.Id{waits}) {
				t.Errorf("the source was asked for %v, want the compute plan's network alone", asked)
			}
			served := testDnsSnapshotRows(t, ctx, root)
			for networkId, flags := range map[server.Id][2]bool{gains: {true, true}, loses: {false, false}, waits: {true, false}} {
				testDnsCommunityRequireFlags(t, ctx, root, networkId, flags[0], flags[1])
				apex := GetNetworkLabel(ctx, networkId, root) + "." + root
				testDnsEdgeServed(t, served, "*."+apex, flags[0])
				testDnsEdgeServed(t, served, apex, flags[1])
			}
		}
	})
}

// A suspended Community zone keeps its flags with its rows: the refresh leaves it, a write the suspension refuses,
// committed as a label's draw or a reclaim commits it, moves neither, and the pass counts it waiting. A lift uses
// current verification in the same journal write, whether verification was lost or gained during the suspension.
func TestDnsCommunityEdgeRecordsWaitOutASuspension(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		defer Testing_SetDnsUserRoot(strings.TrimSuffix(root, "."))()
		defer SetDnsEdgePublishedSource(func(ctx context.Context, networkId server.Id, now time.Time) (*DnsEdgePublished, error) {
			return &DnsEdgePublished{}, nil
		})()
		networkId, adminUserId, apex := testDnsUnverifiedNetwork(t, ctx, root)
		testAddPasswordAuth(t, ctx, adminUserId, UserAuthTypeEmail, true)
		if !UpdateNetworkVerified(ctx, networkId) {
			t.Fatal("a verified email did not verify")
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)

		if err := SuspendZone(ctx, networkId, "abuse", nil); err != nil {
			t.Fatal(err)
		}
		testDnsSetPasswordAuthVerified(t, ctx, adminUserId, false)
		if UpdateNetworkVerified(ctx, networkId) {
			t.Fatal("verified once its sign-in was not")
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)
		var writeErr error
		server.Tx(ctx, func(tx server.PgTx) {
			_, writeErr = EnsureNetworkZoneInTx(ctx, tx, networkId, root, nil)
		})
		if !errors.Is(writeErr, ErrDnsZoneSuspended) {
			t.Fatalf("a suspended zone's write answered %v", writeErr)
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)
		result, err := ReconcileDnsEdgeRecords(ctx, server.NowUtc(), nil, DefaultDnsEdgeRecordsReconcileSettings())
		if err != nil || result.NetworkCount != 1 || result.WriteCount != 0 || result.WaitingCount != 1 || result.FailedCount != 0 {
			t.Fatalf("the pass over a suspended zone did %+v, %v", result, err)
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)

		beforeLift := testDnsRootSerial(t, ctx, root)
		if err := Restore(ctx, networkId, ""); err != nil {
			t.Fatal(err)
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, false, false)
		served := testDnsSnapshotRows(t, ctx, root)
		testDnsEdgeServed(t, served, "*."+apex, false)
		testDnsEdgeServed(t, served, apex, false)
		journal := testDnsJournal(t, ctx, root, beforeLift)
		if len(journal) != 1 {
			t.Fatalf("an unverified lift wrote %d journal rows", len(journal))
		}
		if slices.ContainsFunc(journal[0].Upserts, func(set dnsservice.DnsRecordSet) bool {
			return set.Kind == dnsservice.DnsRecordKindEdge
		}) {
			t.Fatal("an unverified lift journaled held edge addresses")
		}
		result, err = ReconcileDnsEdgeRecords(ctx, server.NowUtc(), nil, DefaultDnsEdgeRecordsReconcileSettings())
		if err != nil || result.WriteCount != 0 || result.WaitingCount != 0 || result.FailedCount != 0 {
			t.Fatalf("the pass once restored did %+v, %v", result, err)
		}

		if err := SuspendZone(ctx, networkId, "abuse", nil); err != nil {
			t.Fatal(err)
		}
		testDnsSetPasswordAuthVerified(t, ctx, adminUserId, true)
		if !UpdateNetworkVerified(ctx, networkId) {
			t.Fatal("the network did not gain verification during the second suspension")
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, false, false)
		beforeLift = testDnsRootSerial(t, ctx, root)
		if err := Restore(ctx, networkId, ""); err != nil {
			t.Fatal(err)
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)
		served = testDnsSnapshotRows(t, ctx, root)
		testDnsEdgeServed(t, served, "*."+apex, true)
		testDnsEdgeServed(t, served, apex, true)
		journal = testDnsJournal(t, ctx, root, beforeLift)
		if len(journal) != 1 {
			t.Fatalf("a verified lift wrote %d journal rows", len(journal))
		}
		upserts := testDnsCommunityUpsertKeys(journal[0])
		for _, key := range testDnsCommunityEdgeKeys(apex) {
			if !slices.Contains(upserts, key) {
				t.Errorf("a verified lift omitted %+v from its journal write", key)
			}
		}
	})
}

func TestDnsCommunityEdgeRecordsLiftDuringRootRestore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		networkId, adminUserId, apex := testDnsUnverifiedNetwork(t, ctx, root)
		userAddress := testDnsUserA(apex, "192.0.2.1")
		if _, err := DnsWrite(ctx, &DnsWriteArgs{Root: root, NetworkId: networkId, Upserts: []dnsservice.DnsRecordSet{userAddress}}); err != nil {
			t.Fatal(err)
		}
		if err := SuspendZone(ctx, networkId, "abuse", nil); err != nil {
			t.Fatal(err)
		}
		laterNetworkId, laterAdminUserId, laterApex := testDnsUnverifiedNetwork(t, ctx, root)
		if err := SuspendZone(ctx, laterNetworkId, "abuse", nil); err != nil {
			t.Fatal(err)
		}
		beforeLift := testDnsRootSerial(t, ctx, root)
		if err := SetDnsRestoring(ctx, root, true); err != nil {
			t.Fatal(err)
		}
		testAddPasswordAuth(t, ctx, adminUserId, UserAuthTypeEmail, true)
		testAddPasswordAuth(t, ctx, laterAdminUserId, UserAuthTypeEmail, true)
		if err := Restore(ctx, networkId, ""); err != nil {
			t.Fatal(err)
		}
		requireDnsSerial(t, ctx, root, beforeLift)
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, true)
		restoreSerial, err := CommitDnsRestore(ctx, nil, root, server.NewId(), beforeLift)
		if err != nil {
			t.Fatal(err)
		}
		served := testDnsSnapshotRows(t, ctx, root)
		for _, key := range testDnsCommunityEdgeKeys(apex) {
			set, ok := served[key]
			if key == userAddress.Key() {
				if !ok || !dnsRecordSetsEqual(&set, &userAddress) {
					t.Errorf("root restore changed the existing user address to %+v", set)
				}
				continue
			}
			if !ok || set.Kind != dnsservice.DnsRecordKindEdge || set.Ttl != dnsZoneTtl().Edge {
				t.Errorf("root restore snapshot has %+v at %+v", set, key)
			}
		}
		if err := Restore(ctx, laterNetworkId, ""); !errors.Is(err, dnsservice.ErrDnsRestoring) {
			t.Fatalf("lift after restore publication returned %v", err)
		}
		requireDnsSerial(t, ctx, root, restoreSerial)
		testDnsCommunityRequireFlags(t, ctx, root, laterNetworkId, false, false)
		served = testDnsSnapshotRows(t, ctx, root)
		if _, held := served[dnsservice.DnsRecordKey{Owner: laterApex, Type: dnsservice.DnsWithheldType}]; !held {
			t.Fatal("a deferred lift changed the published snapshot")
		}
		testDnsEdgeServed(t, served, laterApex, false)
		if err := SetDnsRestoring(ctx, root, false); err != nil {
			t.Fatal(err)
		}
		if err := Restore(ctx, laterNetworkId, ""); err != nil {
			t.Fatal(err)
		}
		requireDnsSerial(t, ctx, root, restoreSerial+1)
		testDnsCommunityRequireFlags(t, ctx, root, laterNetworkId, true, true)
		journal := testDnsJournal(t, ctx, root, restoreSerial)
		if len(journal) != 1 {
			t.Fatalf("the retried lift wrote %d journal rows", len(journal))
		}
		upserts := testDnsCommunityUpsertKeys(journal[0])
		for _, key := range testDnsCommunityEdgeKeys(laterApex) {
			if !slices.Contains(upserts, key) {
				t.Errorf("the retried lift omitted %+v from its journal write", key)
			}
		}
	})
}

func TestDnsCommunityEdgeRecordsExpiryKeepsLaterSuspensions(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		dueRoot := testDnsRoot(t, ctx)
		laterRoot := testDnsRoot(t, ctx)
		networkId, adminUserId, dueApex := testDnsUnverifiedNetwork(t, ctx, dueRoot)
		laterLabel, err := EnsureNetworkLabel(ctx, networkId, laterRoot)
		if err != nil {
			t.Fatal(err)
		}
		now := server.NowUtc()
		expired, extended := now.Add(-time.Hour), now.Add(time.Hour)
		if err := SuspendZone(ctx, networkId, "abuse", &expired); err != nil {
			t.Fatal(err)
		}
		testAddPasswordAuth(t, ctx, adminUserId, UserAuthTypeEmail, true)
		if _, err := changeDnsSuspensionAtRoot(ctx, laterRoot, networkId, nil, func(suspension *dnsSuspension) {
			suspension.until = &extended
		}); err != nil {
			t.Fatal(err)
		}
		laterSerial := testDnsRootSerial(t, ctx, laterRoot)
		if lifted, err := changeDnsSuspensionAtRoot(ctx, laterRoot, networkId, &now, liftDnsZoneSuspension); err != nil || lifted {
			t.Fatalf("stale expiry candidate lifted an extended suspension: %t, %v", lifted, err)
		}
		if lifted, err := LiftExpiredDnsSuspensions(ctx, now); err != nil || lifted != 1 {
			t.Fatalf("expiry lifted %d networks, %v", lifted, err)
		}
		testDnsCommunityRequireFlags(t, ctx, dueRoot, networkId, true, true)
		testDnsEdgeServed(t, testDnsSnapshotRows(t, ctx, dueRoot), dueApex, true)
		testDnsCommunityRequireFlags(t, ctx, laterRoot, networkId, false, false)
		requireDnsSerial(t, ctx, laterRoot, laterSerial)

		if _, err := changeDnsSuspensionAtRoot(ctx, laterRoot, networkId, nil, func(suspension *dnsSuspension) {
			suspension.reason = "new-abuse-hold"
			suspension.until = nil
		}); err != nil {
			t.Fatal(err)
		}
		cutoff := extended.Add(time.Second)
		if lifted, err := changeDnsSuspensionAtRoot(ctx, laterRoot, networkId, &cutoff, liftDnsZoneSuspension); err != nil || lifted {
			t.Fatalf("stale expiry candidate lifted an indefinite suspension: %t, %v", lifted, err)
		}
		requireDnsSerial(t, ctx, laterRoot, laterSerial)
		laterApex := laterLabel + "." + laterRoot
		served := testDnsSnapshotRows(t, ctx, laterRoot)
		if _, held := served[dnsservice.DnsRecordKey{Owner: laterApex, Type: dnsservice.DnsWithheldType}]; !held {
			t.Fatal("expiry removed the later root's suspension")
		}
		testDnsEdgeServed(t, served, laterApex, false)
		if err := Restore(ctx, networkId, ""); err != nil {
			t.Fatal(err)
		}
		testDnsEdgeServed(t, testDnsSnapshotRows(t, ctx, laterRoot), laterApex, true)
	})
}

func TestDnsCommunityEdgeRecordsReadVerificationAndTierAtTheSameTime(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		end := server.NowUtc().Truncate(time.Microsecond)
		start := end.Add(-time.Hour)
		networkId, _ := testVerifiedNetwork(t, ctx, end)
		AddTransferBalance(ctx, &TransferBalance{
			NetworkId:             networkId,
			StartTime:             start,
			EndTime:               end,
			StartBalanceByteCount: 1024,
			BalanceByteCount:      1024,
			NetRevenue:            UsdToNanoCents(5),
			Pro:                   true,
		})
		testingStoragePlanComputeTier(t, ctx, networkId, sidecarmodel.ComputeTierStateActive)
		check := func(at time.Time, wantVerified, wantCommunity bool) {
			server.Db(ctx, func(conn server.PgConn) {
				verified, community := dnsZoneVerificationWithQuery(ctx, conn, networkId, at)
				if verified != wantVerified || community != wantCommunity {
					t.Errorf("at %v policy reads verified=%t community=%t, want %t and %t", at, verified, community, wantVerified, wantCommunity)
				}
			})
		}
		check(start, true, false)
		check(end, false, true)
		testDnsCommunityHead(ctx, networkId)
		check(end, false, false)
	})
}

func TestDnsCommunityEdgeRecordsLiftKeepsGraceGrants(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		networkId, _, apex := testDnsUnverifiedNetwork(t, ctx, root)
		testDnsCommunityHead(ctx, networkId)
		if _, err := SyncDnsEdgeRecords(ctx, networkId, root, DnsEdgeGrants{Wildcard: true}); err != nil {
			t.Fatal(err)
		}
		if err := SuspendZone(ctx, networkId, "abuse", nil); err != nil {
			t.Fatal(err)
		}
		if err := Restore(ctx, networkId, ""); err != nil {
			t.Fatal(err)
		}
		testDnsCommunityRequireFlags(t, ctx, root, networkId, true, false)
		served := testDnsSnapshotRows(t, ctx, root)
		testDnsEdgeServed(t, served, "*."+apex, true)
		testDnsEdgeServed(t, served, apex, false)
	})
}

// One name as a test compares it.
type testCommunityPublishedName struct {
	networkId   server.Id
	host        string
	port        int
	label       string
	name        string
	audience    protocol.AclAudience
	openRoutes  bool
	visitorPays protocol.AclVisitorPays
	expireTime  time.Time
}

// Every page of the list from the start under settings.
func testCommunityPublishedNamesAll(t testing.TB, ctx context.Context, now time.Time, settings *TlsPublishedNamesSettings) []testCommunityPublishedName {
	t.Helper()
	got := []testCommunityPublishedName{}
	var cursor *TlsPublishedNamesCursor
	for pageCount := 0; ; pageCount += 1 {
		names, next, err := ListTlsPublishedNamesWithSettings(ctx, cursor, now, settings)
		if err != nil {
			t.Fatal(err)
		}
		if settings.Limit < len(names) {
			t.Fatalf("a page of %d past its limit %d", len(names), settings.Limit)
		}
		for _, name := range names {
			got = append(got, testCommunityPublishedName{
				networkId:   name.NetworkId,
				host:        name.Host,
				port:        name.Port,
				label:       name.Label,
				name:        name.Name,
				audience:    name.Audience,
				openRoutes:  name.OpenRoutes,
				visitorPays: name.VisitorPays,
				expireTime:  name.ExpireTime,
			})
		}
		if next == nil {
			return got
		}
		if len(names) == 0 || 100 < pageCount {
			t.Fatalf("a page of %d names gave a cursor, page %d", len(names), pageCount)
		}
		cursor = next
	}
}

// Registers names as one client's whole set in the network's listing on store.
func testCommunityRegister(t testing.TB, ctx context.Context, store *SocketStore, networkId server.Id, names ...string) {
	t.Helper()
	registrations := []*sidecar.SocketRegistration{
		// a blinded name beside them, which no reader of tls/ names takes
		testSocketStoreRegistration(),
	}
	for _, name := range names {
		registrations = append(registrations, testSocketStoreEdgeRegistration(name))
	}
	testSocketStoreApplyWhole(t, ctx, store, connect.Id(networkId), testSocketStoreId(), 1, registrations...)
}

// §21's published-names list on Community (D-TLS-16): a Community network lists each live tls/ registration under its
// label, the system publish's and @ included, every one open, and no other namespace's; a grace lists its frozen
// grants and its registrations both, a grant keeping its terms; a Pro network whose store is its own devices' lists its
// registrations as Community does; a compute plan's network lists its grants alone and one with no log nothing, neither
// read from sockets, nor a Community network with no label; every page size gives each name once;
// a listing that does not read, or no live-names source, fails the page; a name goes once its lease ends; and with
// Community's rules off the list is the grants' alone.
func TestTlsPublishedNamesCommunityTakesLiveRegistrations(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		root := testDnsRoot(t, ctx)
		rootName := strings.TrimSuffix(root, ".")
		now := server.NowUtc()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := NewSocketStore(clock, nil)

		labeled := func(head bool, pro bool) (server.Id, string) {
			networkId := testDnsEdgeNetwork(ctx)
			if head {
				testDnsCommunityHead(ctx, networkId)
			}
			if pro {
				testDnsCommunityPro(t, ctx, networkId)
			}
			label, err := EnsureNetworkLabel(ctx, networkId, root)
			if err != nil {
				t.Fatal(err)
			}
			return networkId, label
		}
		community, communityLabel := labeled(false, false)
		grace, graceLabel := labeled(true, false)
		pro, proLabel := labeled(true, true)
		paid, _ := labeled(false, true)
		localPro, localProLabel := labeled(false, false)
		testNetworkLogLocalPro(ctx, localPro, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		unlabeled := testDnsEdgeNetwork(ctx)
		testCommunityRegister(t, ctx, store, community, "tls/443/shop", "tls/8443/shop", "tls/443/@", sidecar.SocketSystemPublishName, "smtp/25/mx")
		testCommunityRegister(t, ctx, store, grace, "tls/443/blog", "tls/443/extra")
		testCommunityRegister(t, ctx, store, pro, "tls/443/unlisted")
		testCommunityRegister(t, ctx, store, paid, "tls/443/ghost")
		testCommunityRegister(t, ctx, store, localPro, "tls/443/home")
		testCommunityRegister(t, ctx, store, unlabeled, "tls/443/nowhere")

		served := func(host string, label string) string {
			if host == "@" {
				return label + "." + rootName
			}
			return host + "." + label + "." + rootName
		}
		grantExpireTime := now.Add(time.Hour).UTC()
		grants := map[server.Id][]*TlsPublishedName{
			grace: {{
				Host: "blog", Port: 443, Label: graceLabel, Name: served("blog", graceLabel),
				Audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS, ExpireTime: grantExpireTime,
			}},
			pro: {{
				Host: "api", Port: 443, Label: proLabel, Name: served("api", proLabel),
				Audience: protocol.AclAudience_ACL_AUDIENCE_PUBLIC,
			}},
		}
		grantsAsked := map[server.Id]int{}
		SetTlsPublishedNamesSource(func(ctx context.Context, networkId server.Id, sourceNow time.Time) ([]*TlsPublishedName, error) {
			grantsAsked[networkId] += 1
			return grants[networkId], nil
		})
		defer SetTlsPublishedNamesSource(nil)
		liveAsked := map[server.Id]int{}
		liveNames := func(ctx context.Context, networkId server.Id) ([]string, error) {
			liveAsked[networkId] += 1
			return store.LiveTlsNames(ctx, connect.Id(networkId))
		}
		SetTlsLiveNamesSource(liveNames)
		defer SetTlsLiveNamesSource(nil)

		open := func(networkId server.Id, host string, port int, label string) testCommunityPublishedName {
			return testCommunityPublishedName{
				networkId:  networkId,
				host:       host,
				port:       port,
				label:      label,
				name:       served(host, label),
				audience:   protocol.AclAudience_ACL_AUDIENCE_PUBLIC,
				openRoutes: true,
			}
		}
		byNetwork := map[server.Id][]testCommunityPublishedName{
			community: {
				open(community, "@", 443, communityLabel),
				open(community, "mta-sts", 443, communityLabel),
				open(community, "shop", 443, communityLabel),
				open(community, "shop", 8443, communityLabel),
			},
			grace: {
				{
					networkId: grace, host: "blog", port: 443, label: graceLabel, name: served("blog", graceLabel),
					audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS, expireTime: grantExpireTime,
				},
				open(grace, "extra", 443, graceLabel),
			},
			localPro: {open(localPro, "home", 443, localProLabel)},
			pro: {
				{networkId: pro, host: "api", port: 443, label: proLabel, name: served("api", proLabel), audience: protocol.AclAudience_ACL_AUDIENCE_PUBLIC},
			},
		}
		wanted := func(byNetwork map[server.Id][]testCommunityPublishedName) []testCommunityPublishedName {
			networkIds := []server.Id{}
			for networkId := range byNetwork {
				networkIds = append(networkIds, networkId)
			}
			slices.SortFunc(networkIds, func(a server.Id, b server.Id) int {
				return bytes.Compare(a[:], b[:])
			})
			want := []testCommunityPublishedName{}
			for _, networkId := range networkIds {
				want = append(want, byNetwork[networkId]...)
			}
			return want
		}
		want := wanted(byNetwork)
		for _, settings := range []*TlsPublishedNamesSettings{
			{Limit: 1000, NetworkBatchCount: 200},
			{Limit: 2, NetworkBatchCount: 2},
			{Limit: 1, NetworkBatchCount: 1},
			{Limit: 3, NetworkBatchCount: 1},
		} {
			if got := testCommunityPublishedNamesAll(t, ctx, now, settings); !slices.Equal(got, want) {
				t.Fatalf("limit %d listed\n%v\nwant\n%v", settings.Limit, got, want)
			}
		}
		for _, networkId := range []server.Id{community, localPro, paid, unlabeled} {
			if 0 < grantsAsked[networkId] {
				t.Errorf("the grants source was asked for %s, which has no log", networkId)
			}
		}
		for _, networkId := range []server.Id{pro, paid, unlabeled} {
			if 0 < liveAsked[networkId] {
				t.Errorf("sockets' listing was read for %s, whose store is hosted", networkId)
			}
		}
		if liveAsked[community] == 0 || liveAsked[grace] == 0 {
			t.Fatalf("sockets' listing was read %v", liveAsked)
		}

		// a listing that does not read fails the page, and with no live-names source the list is unavailable
		listingErr := errors.New("the listing did not read")
		SetTlsLiveNamesSource(func(ctx context.Context, networkId server.Id) ([]string, error) {
			return nil, listingErr
		})
		if names, cursor, err := ListTlsPublishedNames(ctx, nil, now); !errors.Is(err, listingErr) || names != nil || cursor != nil {
			t.Fatalf("a listing that does not read answered %v, %v, %v", names, cursor, err)
		}
		SetTlsLiveNamesSource(nil)
		if names, cursor, err := ListTlsPublishedNames(ctx, nil, now); !errors.Is(err, ErrTlsPublishedNamesUnavailable) || names != nil || cursor != nil {
			t.Fatalf("no live-names source answered %v, %v, %v", names, cursor, err)
		}
		SetTlsLiveNamesSource(liveNames)

		// once the devices' leases end, their names go, and the grace's grant stays
		clock.Advance(socketsservice.DefaultSocketStoreSettings().Lease)
		want = wanted(map[server.Id][]testCommunityPublishedName{
			grace: byNetwork[grace][:1],
			pro:   byNetwork[pro],
		})
		if got := testCommunityPublishedNamesAll(t, ctx, now, DefaultTlsPublishedNamesSettings()); !slices.Equal(got, want) {
			t.Fatalf("once the leases ended the list holds\n%v\nwant\n%v", got, want)
		}

		// with Community's rules off the list is the grants' alone, and sockets' listing is not read
		testCommunityRegister(t, ctx, store, community, "tls/443/shop")
		clear(liveAsked)
		restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: false})
		got := testCommunityPublishedNamesAll(t, ctx, now, DefaultTlsPublishedNamesSettings())
		restore()
		if !slices.Equal(got, want) || len(liveAsked) != 0 {
			t.Fatalf("with Community's rules off the list holds\n%v\nwant\n%v\nreading %v", got, want, liveAsked)
		}
	})
}

// The abuse scan's Community names (D-ABUSE-9): the hosts a Community network's devices register under tls/, as
// sockets sees them, each under its label in a root, the system publish's and @ included, are looked up, each once;
// none once their leases end; a listing that does not read fails the page and moves no cursor; and with Community's
// rules off the network's registrations are no published host.
func TestListAbuseScanNamesTakesACommunityNetworksRegistrations(t *testing.T) {
	requireAbuseScanTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testDnsCommunityOn()()
		now := server.NowUtc()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := NewSocketStore(clock, nil)
		community := testDnsEdgeNetwork(ctx)
		label, err := EnsureNetworkLabel(ctx, community, testAbuseScanRoot)
		if err != nil {
			t.Fatal(err)
		}
		secondRoot := testDnsRoot(t, ctx)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO dns_label (root, label, network_id, kind, state, state_time) VALUES ($1, $2, $3, $4, $5, now())
			`, secondRoot, label, community, DnsLabelKindLabel, DnsLabelStateLive))
		})
		secondRoot = strings.TrimSuffix(secondRoot, ".")
		testCommunityRegister(t, ctx, store, community, "tls/443/shop", "tls/8443/shop", "tls/443/@", sidecar.SocketSystemPublishName, "smtp/25/mx")
		SetTlsPublishedNamesSource(func(ctx context.Context, networkId server.Id, now time.Time) ([]*TlsPublishedName, error) {
			t.Errorf("the grants source was asked for %s, which has no log", networkId)
			return nil, nil
		})
		defer SetTlsPublishedNamesSource(nil)
		liveNames := func(ctx context.Context, networkId server.Id) ([]string, error) {
			return store.LiveTlsNames(ctx, connect.Id(networkId))
		}
		SetTlsLiveNamesSource(liveNames)
		defer SetTlsLiveNamesSource(nil)

		settings := &AbuseScanSettings{PublishedPageCount: 1, PublishedNetworkBatchCount: 1, RecordBatchCount: 2}
		roots := []string{testAbuseScanRoot, secondRoot}
		scanned := func() map[string]server.Id {
			names := map[string]server.Id{}
			var cursor *AbuseScanNamesCursor
			for range 100 {
				page, next, err := ListAbuseScanNames(ctx, cursor, roots, now, settings)
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range page {
					names[name.Name] = name.NetworkId
				}
				if next == nil {
					return names
				}
				cursor = next
			}
			t.Fatal("the scan's names did not end")
			return nil
		}
		want := map[string]server.Id{
			"shop." + label + "." + testAbuseScanRoot:    community,
			label + "." + testAbuseScanRoot:              community,
			"mta-sts." + label + "." + testAbuseScanRoot: community,
			"shop." + label + "." + secondRoot:           community,
			label + "." + secondRoot:                     community,
			"mta-sts." + label + "." + secondRoot:        community,
		}
		if got := scanned(); !maps.Equal(got, want) {
			t.Fatalf("the scan looks up %v, want %v", got, want)
		}

		// a listing that does not read fails the page, which moves no cursor
		SetTlsLiveNamesSource(func(ctx context.Context, networkId server.Id) ([]string, error) {
			return nil, errors.New("the listing did not read")
		})
		if page, next, err := ListAbuseScanNames(ctx, nil, []string{testAbuseScanRoot}, now, settings); err == nil || page != nil || next != nil {
			t.Fatalf("a listing that does not read answered %v, %+v, %v", page, next, err)
		}
		SetTlsLiveNamesSource(liveNames)

		// with Community's rules off the registrations are no published host
		restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: false})
		got := scanned()
		restore()
		if len(got) != 0 {
			t.Fatalf("with Community's rules off the scan looks up %v", got)
		}

		// once the leases end the scan looks up none of them
		clock.Advance(socketsservice.DefaultSocketStoreSettings().Lease)
		if got := scanned(); len(got) != 0 {
			t.Fatalf("once the leases ended the scan looks up %v", got)
		}
	})
}
