package server

import (
	"errors"
	"strconv"
	"testing"
)

func TestMinimumRuntimeMigrationVersionExactPayerTail(t *testing.T) {
	if got := minimumRuntimeMigrationVersion(793, MigrationIdentity); got != 791 {
		t.Fatalf("exact published payer tail requires %d, want 791", got)
	}
	want := MigrationCount()
	switch want {
	case 793:
		want = 791
	case 926:
		want = 925
	case 1009:
		want = 1008
	}
	if got := MinimumRuntimeMigrationVersion(); got != want {
		t.Fatalf("current runtime requires %d, want %d", got, want)
	}
}

// The real list: its last migrations are an authorization code's refresh
// family, 1065, the address a password reset code was sent to, 1066, the
// x402 renewals' unique settle transaction index, 1067, the OpenVPN
// profiles a proxy's revoke revoked, 1068, the Embed terms acceptance without
// an address, 1069, and the index diet's record of the
// transfer_escrow_balance_contract drop, 1070 (below). Before them is network_client's pages kept a tenth free and its
// vacuum at a pace of its own, 1064 (network_client_storage_schema.go), table
// settings no binary reads; it takes no allowance, as a catalog change the
// migrate applies within 35 s (a routine autovacuum of the table yields to it
// after a second), rerun if a holder that does not yield, such as a vacuum to
// prevent wraparound, keeps the lock past its four tries. Before it is the
// provider list's day rows packed to 90%, 1063
// (provider_transfer_rollup_schema.go), a fillfactor no binary reads; it
// takes no allowance, as a catalog change the nightly's migrate applies under
// a five-second lock bound, rerun if a vacuum of the table holds the lock past
// it. Before it is the index of each provider's held
// unique-exit assignments, 1062 (db_proxy_unique_exit_schema.go), built online
// and read only by the release that counts held slots, so it takes no
// allowance; the gated release's epoch keys, 1061
// (extender_release_epoch_key_schema.go), a new table only the release that
// reads it touches, registration v2, 1060, the
// payout holds' extenders, 1059, the unique exits' second key and the verify
// egress keys, 1057 and 1058, and the provider records sweep's three, 1054 to
// 1056, come before it (below). Before them is the provider
// list's hourly transfer rollup, 1053 (provider_transfer_rollup_schema.go):
// new empty tables the taskworker that ships with it fills and the api reads,
// so it takes no allowance. Before it come the verification originals' 30-day
// retention (verify_retention_schema.go): the request index by its
// transition, 1050, and
// the trails by their create time, 1051, both built concurrently, and the
// guards that admit the retention's deletes alone, 1052. The taskworker that
// ships with them deletes through the guards, which refuse it on a head
// without them, so they take no allowance. Before them come the
// OpenVPN profiles of hosted proxies, 1049
// (proxy_client_openvpn_profile_schema.go): a new empty table the api and the
// proxy hosts that ship with it read and write, so it takes no allowance.
// Before it come the SSO sign-ins' provider subject column, 1048
// (sso_provider_sub_schema.go), the crypto payment refund columns, 1047
// (crypto_payment_refund_schema.go), and the non-provider data's
// six, 1041
// to 1046: a client's connect facts (network_client_connect_facts_schema.go),
// the address-keyed account action index
// (account_action_address_retention_schema.go), and the outcomes kept in place
// of countries and places by the mail programs
// (mail_policy_outcomes_schema.go), purchases (purchase_outcomes_schema.go),
// unique exits (unique_exit_place_schema.go) and the extender ledger
// (extender_ledger_split_schema.go). Each of those six adds only what the
// release after it reads and writes, the running release naming its columns
// beside it, so it takes no allowance. Before them come the purchases' reuse
// slots, 1040 (purchase_reuse_schema.go), the durable idempotency record
// table, 1039 (http_idempotency_schema.go), the monitor's write heartbeat
// table, 1038 (monitor_heartbeat_schema.go), the weekly pay-in sweep's tables,
// 1037 (payin_sweep_schema.go), the confidential oauth clients' secret column,
// 1036 (oauth_client_secret_schema.go), the fronts' server key table, 1035
// (platform_auth_schema.go), and the one-click unsubscribe table, 1034
// (email_unsubscribe_schema.go). Every mint reads the bans
// (session.RegisterAndSignInTx refuses a banned network's), every send of a
// stream a recipient can stop reads the unsubscribes, the taskworker's sweep
// reads and writes its tables, every keyed request to a money route claims its
// key in the record table, every Gamma or crypto purchase for an account
// writes its reuse slot, and every crypto invoice and Solana Pay intent the
// api makes, and every credit, reads and writes the refund columns, and every
// SSO sign-in reads and writes the subject column. No service reads the
// heartbeat table, but it takes no allowance: the running release never reads
// it, so it is migrated before the release that writes it, like the others.
//
// The provider records sweep's migrations follow (owner 2026-12-12): the
// extender directory's activation radius, 1054 (extender_history_schema.go),
// which every activation writes and the derive phase reads; the unused
// provider exit day record dropped, 1055 (provider_egress_exit_day_schema.go),
// which no release reads; and the Top 200 members' prefix hash made nullable,
// 1056 (sn_fleet_auto_prefix_schema.go), which this release leaves null once
// the release before is gone. Then the unique exits' second key, 1057
// (db_proxy_unique_exit_schema.go), which every probe ingest writes and the
// allocator and sweeper read, the verify egress keys per scoring window,
// 1058 (db_verify_egress_epoch_key_schema.go), which the trail sweep empties
// whether or not the keys are switched on. The payout holds' record of their
// networks' extenders follows (owner decision 56, 2026-12-12), 1059
// (st_payout_hold_extender_schema.go), which the taskworker writes and the
// ledger build reads.
//
// Registration v2's key history head columns and guards follow, 1060
// (db_client_key_registration_v2.go): the api and the taskworker that ship
// with it read and write the columns, so it takes no allowance. Then the
// gated release's epoch keys, 1061 (extender_release_epoch_key_schema.go),
// which every gated release and the taskworker's release sweep read and
// write. The index of each provider's held unique-exit assignments follows,
// 1062 (db_proxy_unique_exit_schema.go): the running release never reads it,
// and the release that counts a held strict exit's kept slot reads it at
// every draw, insert, confirm and reopen, so it takes no allowance either.
// The provider list's day rows packed to 90% follow, 1063, then network_client's
// storage settings, 1064, as above.
//
// Then an authorization code's refresh family, 1065
// (oauth_code_refresh_family_schema.go), which every code exchange of the
// release after it writes and every reuse of a code reads; the running release
// never names it, so it takes no allowance. Then the address a password reset
// code was sent to, 1066 (user_auth_reset_address_schema.go), a nullable
// column and a partial index that every reset code the api sends, uses or
// replaces reads or writes, which the running release neither reads nor
// writes, so it takes no allowance. Then the x402 renewals' unique settle
// transaction index, 1067 (x402_settle_transaction_schema.go), built online,
// which the api's x402 grants read; the running release writes x402 renewals
// it keeps unique, so it takes no allowance either. Then the OpenVPN profiles
// a proxy's revoke revoked, 1068 (proxy_client_openvpn_profile_revoke_schema.go),
// a new empty table every revoke of the api that ships with it writes and a
// repeated revoke reads; the running release never names it, so it takes no
// allowance. Then the Embed terms acceptance without an address, 1069
// (embed_terms_acceptance_address_schema.go), which clears the stored
// addresses and installs the trigger that blanks every new one; the running
// release still sends an address and the trigger drops it, so it takes no
// allowance. Then the index diet's record of the operator's drop of
// transfer_escrow_balance_contract, 1070 (db_index_diet_migrations.go), a
// DROP INDEX CONCURRENTLY IF EXISTS that no binary reads and that finds
// nothing on Main; it takes no allowance. Then the side tables of a HOT
// contract close, 1071 (contract_hot_close_schema.go): new tables and a
// function, no trigger; the release that ships with them reads the state table
// only after a catalog check, and nothing writes them until the operator's
// triggers. Then the usage archive's capture that leaves no copy of a
// zero-byte snapshot, 1072 (db_provider_usage_archive.go), a function body
// only; the release that ships with it deletes zero-usage contracts at close,
// which a head without it would archive, so it takes no allowance. Then what a
// wallet challenge was issued for and to which network, 1073
// (wallet_auth_challenge_binding_schema.go), two nullable columns that every
// challenge the api that ships with it issues writes and every use reads; a
// head without them refuses every wallet challenge, so it takes no allowance.
// Then the partial index of the paid sweeps, 1074
// (db_sweep_payment_paid_index.go): an index the operator prepares on Main
// first, which no statement names, so it takes no allowance. Then the index
// diet's record of the operator's drop of
// transfer_escrow_sweep_payment_contract, 1075 (db_index_diet_migrations.go),
// a DROP INDEX CONCURRENTLY IF EXISTS that no binary reads and that finds
// nothing on Main; it takes no allowance. Then a parent's active children by
// the parent, 1076 (db_network_client_active_child_index.go), an index built
// online, which the descendant walk of the release that ships with it reads;
// that walk reads the parents' devices while the index is missing or invalid,
// but a head without it leaves every walk on the devices' history, so it
// takes no allowance. Then the network ban warnings, 1077
// (network_ban_warning_schema.go): a new empty table that every hosted proxy
// SMTP attempt of the proxy that ships with it writes, warning a network
// before a ban; a head without it fails every such record, so it takes no
// allowance. Then agents as customers, 1078 (agent_accounts_schema.go): new
// empty tables (an agent's sign-up, agent keys' policies, the clients they
// open, per-key day usage, x402 purchases and x402 Team periods) that the api
// that ships with them reads and writes on every agent sign-up, agent key,
// x402 purchase and client data usage drain; a head without them fails those,
// so it takes no allowance. Then the latency split's stored share, 1079
// (client_reliability_latency_share_schema.go): a nullable column on
// client_reliability that the taskworker that ships with it writes on every
// reliability drain of a treated subnet and every reliability sum reads; a
// head without it fails those statements, so it takes no allowance. Then the
// daily free grant's progress, 1080
// (transfer_balance_grant_progress_schema.go): a new empty table that the
// taskworker that ships with it reads and writes on every batch of the daily
// free grant; a head without it grants no network its day, so it takes no
// allowance. Then what a second Gamma purchase waits for, 1081
// (gamma_second_purchase_schema.go): two nullable columns that the api and the
// taskworker that ship with them write and read on every Gamma purchase; a head
// without them fails those statements, so it takes no allowance.
// Then the Google Play purchases a restore moved, 1082
// (play_purchase_move_schema.go): a new table that the api and the taskworker
// that ship with it read on every Google Play purchase; a head without it fails
// those reads, so it takes no allowance.
// Then the ids of the merged location rows, 1083 (location_merge_schema.go): a
// new empty table that the api and the taskworker that ship with it read with
// every load of the location directory, and the taskworker writes with every
// merge; a head without it fails those statements, so it takes no allowance.
// Then the day a guest account with a store plan was last used, 1084
// (guest_use_day_schema.go): a new table that the restore of a plan reads in the
// api that ships with it; a head without it fails those reads, so it takes no
// allowance.
// Then the provider work session journal's opt-in, 1085
// (db_provider_work_session_opt_in.go), a function body only: without it the
// journal's trigger still appends for the connections of this release, which
// take none of the journal's locks first, so two of them for one client can
// refuse each other and retry. It takes no allowance.
// Then the evidence of the country sites on trial, 1086
// (db_provider_egress_country_trial.go): a new table and a column that the
// taskworker that ships with it reads with every refresh of the country sites; a
// head without it fails those statements, so it takes no allowance.
// Then the providers held in reserve for the countries with too few, 1087
// (provider_country_reserve_schema.go): a new table that the taskworker, the api
// and connect that ship with it read with the reliability rule; a head without it
// fails those reads, so it takes no allowance.
// Then the last destination catalog that loaded, 1088
// (provider_egress_catalog_schema.go): a new table that the api and the taskworker
// that ship with it write with every new catalog, and read when theirs is missing or
// refused; a head without it fails those statements, so it takes no allowance.
// Then the providers whose pings contradict their listed country, 1089
// (provider_country_verdict_schema.go): a new table that the taskworker, the api and
// connect that ship with it read with the hard exclusions; a head without it fails
// those reads, so it takes no allowance.
// Then the real country of a provider, 1090 and 1091 (provider_real_country_schema.go):
// nullable columns that the api, connect and the taskworker that ship with them read and
// write; a head without them fails those statements, so they take no allowance.
// Then which tables hold contracts and what a backup takes out of its copy,
// 1092 and 1093 (backup_contract_table_schema.go, backup_copy_schema.go): a new
// view and a new function that no binary reads, so they take no allowance.
// Then the key columns without planner statistics, 1094
// (key_column_statistics_schema.go): a setting of two small tables that no statement
// depends on. It takes no allowance: it is applied with the head it ships in.
// Then three of Sidecar's own, 1095 to 1097: the re-engagement results' outbound
// measures and the two new Team answers (reengagement_results_schema.go), and the
// consent to the Team's launch notice. The api and the taskworker that ship with them read and
// write each, and a head without one fails those statements, so none takes an
// allowance. Then what the sign-in providers' identity tokens were used for, 1098
// (sign_in_token_use_schema.go): a new empty table that the api that ships with
// it writes on every sign-in with a provider, and the taskworker clears; a head
// without it refuses those sign-ins, so it takes no allowance.
// Agent spending, 1099, requires its admission records before any purchase.
// Behind them stand Sidecar's groups, once they are linked or
// registered (local/sidecar-migrations), and none of those takes one either.
// Binaries require the full head. The list before the groups is pinned: whoever adds
// migration 1100 to it updates this test, and decides there whether binaries with it
// run against a head without it. So does whoever merges a new one of main's, which
// goes before Sidecar's four.
func TestMinimumRuntimeMigrationVersionCurrentList(t *testing.T) {
	if version := KeyColumnStatisticsMigrationVersion(); version != 1094 {
		t.Fatalf("main's last migration, the key columns without planner statistics, stands at %d, want 1094", version)
	}
	if version := TeamLaunchNoticeMigrationVersion(); version != 1097 {
		t.Fatalf("the last of Sidecar's own before its groups, the launch notice's consent, stands at %d, want 1097", version)
	}
	if version := SignInTokenUseSchemaMigrationVersion(); version != 1098 {
		t.Fatalf("what the sign-in tokens were used for, stands at %d, want 1098", version)
	}
	if version := AgentSpendMigrationVersion(); version != 1099 {
		t.Fatalf("agent spending stands at %d, want 1099", version)
	}
	count, required := MigrationCount(), MinimumRuntimeMigrationVersion()
	if !SidecarMg0Linked() && count != 1099 {
		t.Fatalf("%d migrations without Sidecar's groups, want 1099", count)
	}
	if pending := len(sidecarPendingMigrations()); sidecarRegisteredBase == 0 && count != 1099+pending {
		t.Fatalf("%d migrations, want 1099 before %d pending", count, pending)
	}
	if required != count {
		t.Fatalf("%d migrations require head %d, want the full head", count, required)
	}
}

// Migration 1009 only replaces the close evidence guard's function body: a
// binary that carries it runs against head 1008, only for that exact published
// migration, and only while it is the last.
func TestMinimumRuntimeMigrationVersionEvidenceWindowGuardTail(t *testing.T) {
	if got := minimumRuntimeMigrationVersion(1009, MigrationIdentity); got != 1008 {
		t.Fatalf("the published evidence window guard migration requires %d, want 1008", got)
	}
	for _, fail := range []bool{false, true} {
		got := minimumRuntimeMigrationVersion(1009, func(index int) (string, error) {
			if index == 1008 {
				if fail {
					return "", errors.New("identity unavailable")
				}
				return "different published migration", nil
			}
			return MigrationIdentity(index)
		})
		if got != 1009 {
			t.Fatalf("changed migration 1009/error=%v lowered head to %d", fail, got)
		}
	}
	// A migration appended after the guard is required in full, though the
	// guard (identity(1008)) is unchanged.
	got := minimumRuntimeMigrationVersion(1010, func(index int) (string, error) {
		if index == 1009 {
			return "appended migration", nil
		}
		return MigrationIdentity(index)
	})
	if got != 1010 {
		t.Fatalf("a migration appended after the guard lowered head 1010 to %d", got)
	}
}

// Migration 926 only creates planner statistics: a binary that carries it runs
// against head 925, and only for that exact published migration.
func TestMinimumRuntimeMigrationVersionStatisticsTail(t *testing.T) {
	if got := minimumRuntimeMigrationVersion(926, MigrationIdentity); got != 925 {
		t.Fatalf("the published statistics migration requires %d, want 925", got)
	}
	for _, fail := range []bool{false, true} {
		got := minimumRuntimeMigrationVersion(926, func(index int) (string, error) {
			if index == 925 {
				if fail {
					return "", errors.New("identity unavailable")
				}
				return "different published migration", nil
			}
			return MigrationIdentity(index)
		})
		if got != 926 {
			t.Fatalf("changed migration 926/error=%v lowered head to %d", fail, got)
		}
	}
}

func TestMinimumRuntimeMigrationVersionRetainsUnknownHead(t *testing.T) {
	for _, count := range []int{0, 790, 791, 792, 794, 795, 796, 924, 925, 927, 928, 1007, 1008, 1010, 1011} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			calls := 0
			got := minimumRuntimeMigrationVersion(count, func(int) (string, error) {
				calls++
				return "", nil
			})
			if got != count || calls != 0 {
				t.Fatalf("head %d became %d after %d identity reads", count, got, calls)
			}
		})
	}
}

func TestMinimumRuntimeMigrationVersionRejectsChangedPayerTail(t *testing.T) {
	for _, changed := range []int{790, 791, 792} {
		for _, fail := range []bool{false, true} {
			got := minimumRuntimeMigrationVersion(793, func(index int) (string, error) {
				if index == changed {
					if fail {
						return "", errors.New("identity unavailable")
					}
					return "different published migration", nil
				}
				return MigrationIdentity(index)
			})
			if got != 793 {
				t.Fatalf("changed migration %d/error=%v lowered head to %d", changed, fail, got)
			}
		}
	}
}
