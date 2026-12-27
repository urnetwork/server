//go:build sidecar_pending

package model

// The account deletion cleanup and the sidecar's rows (network_deletion_cleanup_sidecar.go): a client's owner row goes
// with it, and a live preservation hold keeps the rows it covers until it ends. QD-1621's rows go in the deletion's
// own transaction: the custom hosts, moving the custom-host map's version; the ACME accounts, with their domains too;
// and the compute rows of a closed account, a live hold copying each first, while an account not closed refuses the
// deletion and the closed account's own rows stay until compute_rollup_day deletes them (QD-1700).

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// Writes an owner row for each of the fixture's clients.
func addDeletedNetworkFixtureOwnerRows(t testing.TB, fixture *Testing_DeletedNetworkFixture) {
	t.Helper()
	ctx := t.Context()
	server.Tx(ctx, func(tx server.PgTx) {
		for _, clientId := range fixture.ClientIds {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_client_owner (client_id, owner_user_id) VALUES ($1, $2)`,
				clientId, fixture.UserId,
			))
		}
	})
}

// A deleted account's clients take their owner rows with them (§7.7): the rows stay while the clients wait for their
// hard delete and go with them, and another network's stay.
func TestDeletedNetworkCleanupRemovesOwnerRowsWithTheirClients(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		addDeletedNetworkFixtureOwnerRows(t, fixture)
		addDeletedNetworkFixtureOwnerRows(t, live)
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture)["network_client_owner"], int64(2))

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), settings)
		if result.Complete || result.NextClientDueTime == nil {
			t.Fatalf("first run = %+v, want clients waiting for the client delay", result)
		}
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture)["network_client_owner"], int64(2))

		deactivateTime := deletedNetworkTestDeactivateTime(t, fixture.ClientIds[0])
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, deactivateTime.Add(settings.ClientReapAfterDeactivate+time.Minute), settings)
		if !result.Complete {
			t.Fatalf("the run after the client delay = %+v, want complete", result)
		}
		connect.AssertEqual(t, result.RowCounts["network_client_owner"], int64(2))
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture), map[string]int64{})
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, live)["network_client_owner"], int64(2))
	})
}

// A deleted network's sidecars hold service tokens for up to 15 minutes, so the deletion owes each bound client's rev/
// object (§7.8), which evs and gkm refuse its writes by. A client bound to no sidecar holds no such token and is owed
// none, and neither is another network's.
func TestNetworkDeletionOwesItsBoundClientsRevocation(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		revStore := newTestRevStore(t)
		// the deletion's own clock is real time, so the fake starts at it
		revStore.clock.AdvanceTo(time.Now())
		SetSidecarRevStore(revStore.store)
		t.Cleanup(func() { SetSidecarRevStore(nil) })
		deleted := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-deleted-"+server.NewId().String()[24:])
		live := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-live-"+server.NewId().String()[24:])
		bound, unbound := deleted.ClientIds[0], deleted.ClientIds[1]
		testAbuseSidecar(t, ctx, deleted.NetworkId, bound)
		testAbuseSidecar(t, ctx, live.NetworkId, live.ClientIds[0])
		held := func(networkId server.Id, clientId server.Id) *sidecar.RevocationRecord {
			t.Helper()
			return revStore.held(t, &SidecarRevocation{NetworkId: networkId, Kind: sidecar.RevocationKindClient, SubjectId: clientId})
		}

		issuedAt := time.Now().Truncate(time.Second)
		deletedNetwork := removeDeletedNetworkFixture(t, deleted)
		RemoveDeletedNetworkData(ctx, deletedNetwork, server.NowUtc(), DefaultDeletedNetworkCleanupSettings())
		record := held(deleted.NetworkId, bound)
		if record == nil {
			t.Fatal("the deleted network's bound client has no rev/ object")
		}
		connect.AssertEqual(t, record.Reason, sidecar.RevocationReasonRemoved)
		if held(deleted.NetworkId, unbound) != nil || held(live.NetworkId, live.ClientIds[0]) != nil {
			t.Fatal("a client that holds no service token, or another network's, was revoked")
		}
		// evs's reader refuses the token the sidecar was issued before the deletion
		settings := sidecar.DefaultRevocationSettings()
		settings.Clock = revStore.clock
		err := sidecar.NewRevocationChecker(revStore.blobs, testRevVerify, settings).Check(ctx, &sidecar.Principal{
			NetworkId: [16]byte(deleted.NetworkId),
			ClientId:  [16]byte(bound),
			Audience:  "evs",
			IssuedAt:  issuedAt,
			ExpiresAt: issuedAt.Add(15 * time.Minute),
		})
		if !errors.Is(err, sidecar.ErrRevocationVoidsToken) {
			t.Fatalf("the deleted network's token is not void: %v", err)
		}
	})
}

// A live preservation hold keeps what it covers of a deleted network (§21.9): its clients go inactive, its rows no
// hold covers go at once, and its API keys, its auth codes, its clients with what is keyed by them and its devices
// wait past the client delay, a batch of many networks leaving it alone too. Once the hold has ended a run removes
// them all.
func TestDeletedNetworkCleanupWaitsForAHold(t *testing.T) {
	requireLegalHoldTables(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultDeletedNetworkCleanupSettings()
		fixture := Testing_CreateDeletedNetworkFixture(ctx, "synthetic-held-"+server.NewId().String()[24:])
		addDeletedNetworkFixtureOwnerRows(t, fixture)
		holdEndTime := server.NowUtc().AddDate(0, 0, 90)
		testRetentionHold(t, ctx, fixture.NetworkId, server.NowUtc().Add(-time.Hour), holdEndTime)
		rowsBefore := Testing_CountDeletedNetworkFixtureRows(ctx, fixture)

		deletedNetwork := removeDeletedNetworkFixture(t, fixture)
		now := server.NowUtc()
		result := RemoveDeletedNetworkData(ctx, deletedNetwork, now, settings)
		if result.Complete || result.More || result.NextClientDueTime == nil || !result.NextClientDueTime.Equal(now.Add(settings.HoldCheckInterval)) {
			t.Fatalf("the held network's first run = %+v, want its next look at the hold", result)
		}
		connect.AssertEqual(t, result.RowCounts[DeletedNetworkCleanupDeactivatedClients], int64(2))
		connect.AssertEqual(t, result.RowCounts["account_preferences"], int64(1))

		requireHeld := func() {
			t.Helper()
			rows := Testing_CountDeletedNetworkFixtureRows(ctx, fixture)
			for _, table := range []string{
				"account_api_key", "auth_code", "auth_code_role",
				"network_client", "network_client_owner", "network_client_connection", "network_client_location",
				"device",
			} {
				if rows[table] != rowsBefore[table] || rows[table] == 0 {
					t.Fatalf("the hold keeps %d %s rows, want the %d there were", rows[table], table, rowsBefore[table])
				}
			}
			connect.AssertEqual(t, rows["network_client_active"], int64(0))
			connect.AssertEqual(t, rows["account_preferences"], int64(0))
			connect.AssertEqual(t, rows["network_referral_code"], int64(0))
		}
		requireHeld()

		// past the client delay, and in a pass over many networks, the hold still keeps them
		deactivateTime := deletedNetworkTestDeactivateTime(t, fixture.ClientIds[0])
		result = RemoveDeletedNetworkData(ctx, deletedNetwork, deactivateTime.Add(settings.ClientReapAfterDeactivate+time.Minute), settings)
		if result.Complete || 0 < len(result.RowCounts) {
			t.Fatalf("the held network's run past the client delay = %+v, want nothing deleted", result)
		}
		if removed := RemoveDeletedNetworksRows(ctx, []server.Id{fixture.NetworkId}, settings); 0 < len(removed) {
			t.Fatalf("a pass over many networks removed %v of a held network", removed)
		}
		requireHeld()

		result = RemoveDeletedNetworkData(ctx, deletedNetwork, holdEndTime.Add(time.Minute), settings)
		if !result.Complete || result.More {
			t.Fatalf("the run after the hold = %+v, want complete", result)
		}
		connect.AssertEqual(t, Testing_CountDeletedNetworkFixtureRows(ctx, fixture), map[string]int64{})
	})
}

// Each of the sidecar's tables is named once, and none of them is one of main's lists.
func TestDeletedNetworkSidecarTablesAreNamedOnce(t *testing.T) {
	named := map[string]bool{}
	for _, table := range deletedNetworkTables {
		named[table.table] = true
	}
	for _, table := range deletedClientTables {
		named[table] = true
	}
	for table := range deletedNetworkKeptTables {
		named[table] = true
	}
	for _, table := range deletedNetworkSidecarTables {
		if named[table.table] {
			t.Errorf("%s is named twice", table.table)
		}
		named[table.table] = true
		if !table.linked() {
			t.Errorf("%s: a binary with every pending group does not link its group", table.table)
		}
	}
}

// The deletion removes the domain, mail, support and account rows in the first list. The closed compute account
// keeps until compute_rollup_day can retire it (QD-1700).
var (
	deletedNetworkOwedGoneTables = []string{
		"network_dns_custom_host", "network_tls_account", "mail_dns_check", "mail_dns_observation", "smtp_dmarc_source", "feedback_pause",
		"compute_terms", "compute_auto_renew", "compute_other_plan", "compute_abuse_hold", "compute_credit_closed", "compute_overrun_question", "compute_direct_mismatch",
		"compute_mcp_enclave",
	}
	deletedNetworkOwedKeptTables = []string{"compute_account", "compute_charge_total", "compute_charge_pruned",
		// entry 23's (DESIGN-SECOND-PASS.md §48.17), owed until the closure cancels their subscriptions
		"compute_tier", "compute_paygo", "compute_paygo_setup", "compute_paygo_usage"}
)

// An ACME account row of the network for domain, as POST /tls/custom-account's create writes it.
func addDeletedNetworkTlsAccount(t testing.TB, ctx context.Context, networkId server.Id, domain string) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_tls_account (network_id, domain, ca, account_uri, key_seq, key_thumbprint, key_repo_id, create_time)
				VALUES ($1, $2, 'letsencrypt', $3, 1, $4, $5, now())
			`,
			networkId,
			domain,
			"https://acme.example/acct/"+server.NewId().String(),
			[]byte("synthetic-thumbprint"),
			server.NewId(),
		))
	})
}

// The network's rows in each compute table QD-1621 names: its account in state, a lifetime total and a pruned sum,
// the web search clause accepted, both auto-renew modes with a store plan's reference, an operator's hold and a
// direct call's mismatch.
func addDeletedNetworkComputeRows(t testing.TB, ctx context.Context, networkId server.Id, state sidecarmodel.ComputeAccountState) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO compute_account (network_id, state, negative_floor_nano_usd, version, update_time) VALUES ($1, $2, 0, 1, now())`,
			networkId,
			int16(state),
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_charge_total (network_id, kind, provider, input_tokens, output_tokens, cached_tokens,
					seconds, egress_bytes, searches, amount_nano_usd, refunded_nano_usd, count)
				VALUES ($1, $2, 1, 10, 20, 0, 0, 0, 0, 3000, 0, 1)
			`,
			networkId,
			int16(sidecarmodel.ComputeChargeKindInference),
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO compute_charge_pruned (network_id, kind, amount_nano_usd, count) VALUES ($1, $2, 1000, 1)`,
			networkId,
			int16(sidecarmodel.ComputeChargeKindInference),
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO compute_terms (network_id, clause, terms_version, user_id, accept_time) VALUES ($1, $2, 1, $3, now())`,
			networkId,
			sidecarmodel.ComputeTermsClauseWebSearch,
			server.NewId(),
		))
		for _, mode := range []sidecarmodel.ComputeAutoRenewMode{sidecarmodel.ComputeAutoRenewModeThreshold, sidecarmodel.ComputeAutoRenewModeMonthly} {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO compute_auto_renew (network_id, mode, enabled, market, update_time, store_ref) VALUES ($1, $2, false, $3, now(), $4)`,
				networkId,
				int16(mode),
				int16(sidecarmodel.ComputeMarketGooglePlay),
				"synthetic-store-ref",
			))
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_other_plan (network_id, market, market_ref, tier, period_start, period_end, refunded, renews, stop, try_count, create_time, update_time)
				VALUES ($1, $2, 'synthetic-other-store-ref', $3, now(), now(), false, false, $4, 0, now(), now())
			`,
			networkId,
			int16(sidecarmodel.ComputeMarketGooglePlay),
			int16(sidecarmodel.ComputeTierLevelMini),
			int16(sidecarmodel.ComputeOtherPlanStopDone),
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO compute_abuse_hold (network_id, reason, hold_staff_id, hold_time, version) VALUES ($1, $2, $3, now(), 1)`,
			networkId,
			int16(sidecarmodel.ComputeAbuseHoldReasonMining),
			server.NewId(),
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_direct_mismatch (op_key, network_id, provider, catalog_id, served_model, mismatch_time)
				VALUES ($1, $2, 1, 'synthetic-declared', 'synthetic-served', now())
			`,
			server.NewId(),
			networkId,
		))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO compute_overrun_question (network_id,provider,paused,revision) VALUES ($1,2,true,2)`, networkId))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO compute_credit_closed (network_id, start_time, seen_time, extended_days) VALUES ($1, now(), now(), 0)`, networkId))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_mcp_enclave (network_id, enclave_id, incarnation, sidecar_id, agent_only, last_session_time, create_time)
				VALUES ($1, $2, 1, $3, true, now(), now())
			`,
			networkId,
			server.NewId(),
			server.NewId(),
		))
		// a compute tier bought in a store and pay as you go on Stripe (DESIGN-SECOND-PASS.md §48.17)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
				VALUES ($1, $2, $3, 'synthetic-original-transaction', now(), now() + interval '30 days', $4, now())
			`,
			networkId,
			int16(sidecarmodel.ComputeTierLevelMini),
			int16(sidecarmodel.ComputeMarketAppStore),
			int16(sidecarmodel.ComputeTierStateActive),
		))
		// A Stripe subscription names one network. Keep its private setup
		// and usage alongside the public row until closure finishes.
		suffix := networkId.String()
		subscription := "sub_synthetic_" + suffix
		customer := "cus_synthetic_" + suffix
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_paygo (network_id, stripe_sub, threshold_nano_usd, bill_at_nano_usd, cap_nano_usd, period_start,
					period_blocks_nano_usd, first_paid, state, update_time)
				VALUES ($1, $3, 5000000000, 50000000000, 200000000000, now(), 5000000000, false, $2, now())
			`,
			networkId,
			int16(sidecarmodel.ComputePaygoStateOn),
			subscription,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_paygo_setup (network_id, setup_id, member_id, payer_hash, customer_id, item_id, anchor, team)
				VALUES ($1, $2, $3, $4, $5, $6, now(), false)
			`,
			networkId, "seti_synthetic_"+suffix, server.NewId(), []byte("synthetic-payer"), customer, "si_synthetic_"+suffix,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO compute_paygo_usage (reference, network_id, stripe_sub, customer_id, create_time, sent)
				VALUES ($1, $2, $3, $4, now(), true)
			`,
			"block_synthetic_"+suffix, networkId, subscription, customer,
		))
	})
}

// Seed the departing network's mail data and support pause so deletion can be checked across related tables.
func addDeletedNetworkMailRows(t testing.TB, ctx context.Context, networkId server.Id, domain string) {
	t.Helper()
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		check := &mailDnsCheck{
			MailRecord: MailRecord{Owner: domain + ".", Type: "MX", State: "ok", Want: "10 mx.example.", Have: "10 mx.example."},
			domain:     domain, kind: "custom", lastCheck: now, lastPass: &now,
		}
		check.store(ctx, tx, networkId)
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO mail_dns_observation (network_id, domain, owner, rrtype, checked_at, result)
				SELECT network_id, domain, owner, rrtype, $2, 'missing' FROM mail_dns_check WHERE network_id = $1
				ON CONFLICT DO NOTHING
			`,
			networkId,
			now,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO feedback_pause (network_id, agent, author, create_time) VALUES ($1, 'synthetic-agent', 'synthetic-author', $2)`,
			networkId, now,
		))
		testMailDnsSourceRow(ctx, tx, networkId, domain, now)
	})
}

// A support agent's pause of the network.
func addDeletedNetworkFeedbackPause(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO feedback_pause (network_id, agent, author, create_time) VALUES ($1, 'synthetic-agent', 'synthetic-operator', now())`,
			networkId,
		))
	})
}

// How many rows of the network each deletion table holds.
func countDeletedNetworkOwedRows(t testing.TB, ctx context.Context, networkId server.Id) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		for _, table := range append(slices.Clone(deletedNetworkOwedGoneTables), deletedNetworkOwedKeptTables...) {
			var count int64
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE network_id = $1`, networkId).Scan(&count))
			counts[table] = count
		}
	})
	return counts
}

// A custom-host world holding rows in each deletion table: an active weak-mode host, which the map holds, a pending
// strong-mode one, the ACME accounts of its verified domain and of a domain a removal before QD-1621 left behind, and
// compute rows of an account in state.
func newDeletedNetworkOwedWorld(t testing.TB, ctx context.Context, state sidecarmodel.ComputeAccountState) (*testDnsCustomHostWorld, string) {
	t.Helper()
	world := newTestDnsCustomHostWorld(t, ctx)
	weak := "blog." + world.domain
	if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: weak, Owner: "shop." + world.apex, Mode: sidecar.DnsCustomHostModeWeak, WeakDisclosureAccepted: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := world.add(ctx, &sidecar.DnsCustomHostAddRequest{Host: "shop." + world.domain, Owner: "shop." + world.apex}); err != nil {
		t.Fatal(err)
	}
	addDeletedNetworkTlsAccount(t, ctx, world.networkId, world.domain)
	addDeletedNetworkTlsAccount(t, ctx, world.networkId, "removed-"+world.domain)
	addDeletedNetworkMailRows(t, ctx, world.networkId, world.domain)
	addDeletedNetworkFeedbackPause(t, ctx, world.networkId)
	addDeletedNetworkComputeRows(t, ctx, world.networkId, state)
	return world, weak
}

// The custom-host map's newest version of root, with its hosts.
func deletedNetworkCustomHostMap(t testing.TB, ctx context.Context, root string) (uint64, []string) {
	t.Helper()
	customHostMap, err := GetDnsCustomHostMap(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if customHostMap == nil {
		return 0, []string{}
	}
	return customHostMap.Version, customHostMap.Hosts
}

// A deleted network's rows in the deletion tables go in its deletion's own transaction (QD-1621): its custom hosts, the
// active one leaving the custom-host map at a new version; its ACME accounts, its verified domain's and one a domain's
// removal left; and its closed compute account's terms, auto-renew rows, operator's hold and mismatches. The closed
// account, its lifetime total and its pruned sum stay under the rollup's retention (QD-1700).
// Another network's ACME account and compute rows stay.
func TestDeletedNetworkOwedRowsGoInTheDeletion(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		world, weak := newDeletedNetworkOwedWorld(t, ctx, sidecarmodel.ComputeAccountStateClosed)
		liveId := server.NewId()
		Testing_CreateNetwork(ctx, liveId, "live-"+liveId.String()[24:], server.NewId())
		addDeletedNetworkTlsAccount(t, ctx, liveId, "live-"+world.domain)
		addDeletedNetworkMailRows(t, ctx, liveId, "live-"+world.domain)
		addDeletedNetworkFeedbackPause(t, ctx, liveId)
		addDeletedNetworkComputeRows(t, ctx, liveId, sidecarmodel.ComputeAccountStateActive)
		liveBefore := countDeletedNetworkOwedRows(t, ctx, liveId)

		before := countDeletedNetworkOwedRows(t, ctx, world.networkId)
		connect.AssertEqual(t, before["network_dns_custom_host"], int64(2))
		connect.AssertEqual(t, before["network_tls_account"], int64(2))
		for _, table := range append(slices.Clone(deletedNetworkOwedGoneTables[2:]), deletedNetworkOwedKeptTables...) {
			if before[table] == 0 {
				t.Fatalf("the fixture holds no %s row", table)
			}
		}
		versionBefore, hostsBefore := deletedNetworkCustomHostMap(t, ctx, world.root)
		if !slices.Contains(hostsBefore, weak) {
			t.Fatalf("the map at %d holds %v, want the weak host", versionBefore, hostsBefore)
		}

		if removed, _ := RemoveNetwork(ctx, world.networkId, nil); !removed {
			t.Fatal("the deletion was refused")
		}
		after := countDeletedNetworkOwedRows(t, ctx, world.networkId)
		for _, table := range deletedNetworkOwedGoneTables {
			if after[table] != 0 {
				t.Errorf("%d %s rows outlive their network", after[table], table)
			}
		}
		for _, table := range deletedNetworkOwedKeptTables {
			if after[table] != before[table] {
				t.Errorf("%s: %d rows, want the closed account's %d kept", table, after[table], before[table])
			}
		}
		versionAfter, hostsAfter := deletedNetworkCustomHostMap(t, ctx, world.root)
		if versionAfter <= versionBefore || slices.Contains(hostsAfter, weak) {
			t.Fatalf("the map after the deletion is %d %v, want a version past %d without the weak host", versionAfter, hostsAfter, versionBefore)
		}
		connect.AssertEqual(t, countDeletedNetworkOwedRows(t, ctx, liveId), liveBefore)

		owed := deletedNetworkSidecarTableNames(deletedNetworkSidecarOwed)
		slices.Sort(owed)
		connect.AssertEqual(t, owed, []string{"compute_paygo", "compute_paygo_setup", "compute_paygo_usage", "compute_tier"})
		retained := deletedNetworkSidecarTableNames(deletedNetworkSidecarRetained)
		for _, table := range []string{"compute_account", "compute_charge_total", "compute_charge_pruned"} {
			if !slices.Contains(retained, table) {
				t.Errorf("%s is absent from the rollup's retention", table)
			}
		}
		deletedTables := deletedNetworkDeletedTableNames()
		keptReasons := deletedNetworkKeptTableReasons()
		for _, table := range deletedNetworkOwedGoneTables {
			if _, kept := keptReasons[table]; kept || !deletedTables[table] {
				t.Errorf("%s is not classified as going with its network", table)
			}
		}
	})
}

// A held network's deletion copies into its live hold, first, the rows QD-1621's steps delete: the custom hosts, the
// ACME accounts and the compute rows, every column but a store plan's reference, then deletes them.
func TestDeletedNetworkOwedRowsCopiedUnderAHold(t *testing.T) {
	requireLegalHoldTables(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		world, weak := newDeletedNetworkOwedWorld(t, ctx, sidecarmodel.ComputeAccountStateClosed)
		caseId := testRetentionHold(t, ctx, world.networkId, server.NowUtc().AddDate(0, 0, -1), server.NowUtc().AddDate(0, 0, 80))
		before := countDeletedNetworkOwedRows(t, ctx, world.networkId)
		departure := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_dns_custom_host SET mail_policy_mx = $2, mail_policy_departure = $3 WHERE host = $1`,
				weak, []string{"mx1.example", "mx2.example"}, departure,
			))
		})

		if removed, _ := RemoveNetwork(ctx, world.networkId, nil); !removed {
			t.Fatal("the held deletion was refused")
		}
		settings := DefaultAbuseHoldCopySettings()
		tableColumns := map[string][]string{}
		tableRows := map[string][][]*string{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT copied_rows FROM abuse_legal_hold WHERE network_id = $1 AND case_id = $2 AND part > 0 ORDER BY part`, world.networkId, caseId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var body []byte
					server.Raise(result.Scan(&body))
					header, lines, err := ReadHoldCopyPart(body, settings)
					server.Raise(err)
					connect.AssertEqual(t, header.Kind, HoldCopyPartKindDeletion)
					tableColumns[header.Table] = header.Columns
					for _, line := range lines {
						values := []*string{}
						server.Raise(json.Unmarshal(line, &values))
						tableRows[header.Table] = append(tableRows[header.Table], values)
					}
				}
			})
		})
		for _, table := range deletedNetworkOwedGoneTables {
			if int64(len(tableRows[table])) != before[table] {
				t.Errorf("the hold copied %d %s rows, want the %d the deletion removed", len(tableRows[table]), table, before[table])
			}
		}
		for _, table := range deletedNetworkOwedKeptTables {
			if _, copied := tableColumns[table]; copied {
				t.Errorf("the hold copied %s, which the deletion keeps", table)
			}
		}
		if slices.Contains(tableColumns["compute_auto_renew"], "store_ref") {
			t.Error("the hold kept a store plan's reference")
		}
		if slices.Contains(tableColumns["compute_other_plan"], "market_ref") {
			t.Error("the hold kept another plan's reference")
		}
		hosts := []string{}
		hostColumns := tableColumns["network_dns_custom_host"]
		hostIndex := slices.Index(hostColumns, "host")
		for _, values := range tableRows["network_dns_custom_host"] {
			hosts = append(hosts, *values[hostIndex])
			// which mail servers the host's policy named and when it was withdrawn, and neither for a host without one
			policy, departed := values[slices.Index(hostColumns, "mail_policy_mx")], values[slices.Index(hostColumns, "mail_policy_departure")]
			if *values[hostIndex] != weak {
				if policy != nil || departed != nil {
					t.Errorf("the hold gives %s a mail policy", *values[hostIndex])
				}
				continue
			}
			if policy == nil || *policy != "{mx1.example,mx2.example}" || departed == nil || *departed != "2026-12-20 09:30:00" {
				t.Errorf("the hold's copy of %s lacks its mail policy or when that was withdrawn", weak)
			}
		}
		if !slices.Contains(hosts, weak) {
			t.Errorf("the hold's custom hosts %v, want the weak host among them", hosts)
		}
		for _, table := range deletedNetworkOwedGoneTables {
			if count := countDeletedNetworkOwedRows(t, ctx, world.networkId)[table]; count != 0 {
				t.Errorf("%d %s rows outlive the held deletion", count, table)
			}
		}
	})
}

// A network whose compute account is not closed is not deleted: its closure (§9.12) has not run, so the deletion's
// transaction raises sidecarmodel.ErrComputeNetworkOpen and leaves the network, its custom hosts, its ACME accounts
// and its compute rows as they were, the custom-host map unmoved.
func TestDeletedNetworkWithAnOpenComputeAccountIsRefused(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		world, weak := newDeletedNetworkOwedWorld(t, ctx, sidecarmodel.ComputeAccountStateActive)
		before := countDeletedNetworkOwedRows(t, ctx, world.networkId)
		versionBefore, _ := deletedNetworkCustomHostMap(t, ctx, world.root)

		var raised error
		server.HandleError(func() {
			RemoveNetwork(ctx, world.networkId, nil)
		}, func(err error) {
			raised = err
		})
		if !errors.Is(raised, sidecarmodel.ErrComputeNetworkOpen) {
			t.Fatalf("the deletion raised %v, want ErrComputeNetworkOpen", raised)
		}
		connect.AssertEqual(t, countDeletedNetworkOwedRows(t, ctx, world.networkId), before)
		var networkCount int64
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network WHERE network_id = $1`, world.networkId).Scan(&networkCount))
		})
		connect.AssertEqual(t, networkCount, int64(1))
		versionAfter, hostsAfter := deletedNetworkCustomHostMap(t, ctx, world.root)
		if versionAfter != versionBefore || !slices.Contains(hostsAfter, weak) {
			t.Fatalf("the map after the refusal is %d %v, want %d with the weak host", versionAfter, hostsAfter, versionBefore)
		}
	})
}

// A domain's ACME account row goes with it (cert-1; QD-1621), at its removal and at its daily drop; another
// domain's account of the same network stays.
func TestRemovedDomainTakesItsTlsAccount(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		domains := newTestDomains()
		networkId, ownerSession, _ := newTestVerifiedDomain(t, ctx, domains, "team.example")
		added, err := domains.add(&NetworkDomainArgs{Domain: "pending.example"}, ownerSession)
		if err != nil || added.Error != nil {
			t.Fatalf("add: %v %+v", err, added)
		}
		for _, domain := range []string{"team.example", "pending.example", "other.example"} {
			addDeletedNetworkTlsAccount(t, ctx, networkId, domain)
		}
		accountDomains := func() []string {
			found := []string{}
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `SELECT domain FROM network_tls_account WHERE network_id = $1 ORDER BY domain`, networkId)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var domain string
						server.Raise(result.Scan(&domain))
						found = append(found, domain)
					}
				})
			})
			return found
		}

		removed, err := domains.remove(&NetworkDomainArgs{Domain: "team.example"}, ownerSession)
		if err != nil || !removed.Removed {
			t.Fatalf("remove: %v %+v", err, removed)
		}
		connect.AssertEqual(t, accountDomains(), []string{"other.example", "pending.example"})

		// never verified, the domain goes at its 7 days, its account with it
		result := domains.recheck(ctx, domains.advance(domains.settings.DropAfter+time.Hour), nil)
		connect.AssertEqual(t, result.DroppedCount, 1)
		connect.AssertEqual(t, accountDomains(), []string{"other.example"})
	})
}

// A hold copies every column of each table QD-1621's steps delete as the database has it, but a store plan's
// reference, so a column added later is copied or left out by a decision, not by its absence from a list.
func TestDeletedNetworkSidecarHoldTablesNameEveryColumn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		left := map[string][]string{"compute_auto_renew": {"store_ref"}, "compute_other_plan": {"market_ref"}}
		holdTables := deletedNetworkSidecarHoldTables()
		named := []string{}
		for _, table := range holdTables {
			named = append(named, table.table)
			columns := []string{}
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(
					ctx,
					`SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1 ORDER BY ordinal_position`,
					table.table,
				)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var column string
						server.Raise(result.Scan(&column))
						columns = append(columns, column)
					}
				})
			})
			if len(columns) == 0 {
				t.Errorf("%s: no such table", table.table)
				continue
			}
			for _, column := range table.columns {
				if !slices.Contains(columns, column) {
					t.Errorf("%s: the hold copies %s, which the table does not have", table.table, column)
				}
			}
			missed := []string{}
			for _, column := range columns {
				if !slices.Contains(table.columns, column) {
					missed = append(missed, column)
				}
			}
			if !slices.Equal(missed, left[table.table]) {
				t.Errorf("%s: the hold leaves out %v, want %v", table.table, missed, left[table.table])
			}
		}
		slices.Sort(named)
		gone := slices.Clone(deletedNetworkOwedGoneTables)
		slices.Sort(gone)
		connect.AssertEqual(t, named, gone)
	})
}
