//go:build sidecar_pending

package server

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/model"
)

// The migration groups waiting for their own Gn-out (db_migrations_sidecar.go).
// A Gn-out moves only its own group from here into
// db_migrations_sidecar_registered.go and its call into the migrations slice, in
// order, with server/local/sidecar-migrations promote. Every group is additive
// and compatible with the running release (connect/CODESTYLE.md, "Database
// migrations and deploy order"): it adds tables, nullable columns and indexes,
// and the release that is running when it applies neither reads nor writes any
// of them. A group may also replace a function the running release calls, but
// only to widen what it admits. TestSidecarGroupsAreAdditive holds each group to
// that.
//
// Each group concatenates its owners' parts in §19.7's order, then its marker.
// An owner adds its migrations to its own part, inside that part's literal, so
// two tracks adding to one group touch different lines. Promotion moves a group's
// functions as they stand, so they hold only migration values and calls that a
// release build can make too: no helper declared in this file.

// Panics unless the binary may link a pending group (sidecarPendingAllowed). It
// runs in the migrations slice's initializer, so a release leg built with the
// tag by mistake never gets as far as main.
func sidecarPendingMigrations() []any {
	env, _ := Env()
	if !sidecarPendingAllowed(env, testing.Testing()) {
		panic(fmt.Errorf("the sidecar_pending build tag links unregistered migrations and runs only in local, canary or tests, not WARP_ENV=%q", env))
	}
	return slices.Concat(
		sidecarMg0Migrations(),
		sidecarMg1Migrations(),
		sidecarMg2Migrations(),
		sidecarMg5Migrations(),
		sidecarMg6Migrations(),
		sidecarMg7Migrations(),
		sidecarMg8Migrations(),
		sidecarMg9Migrations(),
		sidecarMgC1Migrations(),
		sidecarMgC2Migrations(),
		sidecarMgC3Migrations(),
		sidecarComputeProjectionRecoveryMigrations(),
		sidecarAbuseFlaggerAttributionMigrations(),
		sidecarComputeRollupMigrations(),
		sidecarMg5MailDnsMigrations(),
		// the feedback service's group, after the follow-ups (db_migrations_feedback_pending.go)
		sidecarMgF1Migrations(),
		sidecarFeedbackTriageMigrations(),
		sidecarMailPolicyMigrations(),
		sidecarMailObservationMigrations(),
		sidecarWalletDoubleKeyMigrations(),
		sidecarInviteScimUserMigrations(),
		sidecarTeamChargesMigrations(),
		servicesInquiryMigrations(),
		sidecarMemberSuspensionMigrations(),
		sidecarPlanEndMigrations(),
		sidecarPlanEndNoticeMigrations(),
		// the network names' group (db_migrations_network_names_pending.go)
		networkNamesMigrations(),
		missingCommandMigrations(),
	)
}

// MG0, §7's P0 (§19.7): the owner row that marks a client, and the columns that
// carry an API key's id onto the auth codes it creates. With them, the
// permissive step that admits sidecar and operator-core as the competition's
// eleventh and twelfth source repositories (QD-128, QD-752, QD-1393).
func sidecarMg0Migrations() []any {
	return []any{
		// Set at mint and deleted with its client (§7.7). The marks admin_refused
		// and strict_exp never change. A client with no row is a legacy client
		// (§7.4). member_id, sponsor_user_id and auth_key_id name rows of tables
		// later groups create, so nothing references them yet.
		// acl_subject_client_id is not here: D-ACL-3 and MG2 put it on
		// network_client.
		newSqlMigration(`
			CREATE TABLE network_client_owner (
				client_id uuid NOT NULL,
				owner_user_id uuid NULL,
				member_id uuid NULL,
				sponsor_user_id uuid NULL,
				auth_key_id uuid NULL,
				tagged bool NOT NULL DEFAULT false,
				ephemeral bool NOT NULL DEFAULT false,
				admin_refused bool NOT NULL DEFAULT false,
				strict_exp bool NOT NULL DEFAULT false,
				acl_enforcing bool NOT NULL DEFAULT false,
				declares_no_egress bool NOT NULL DEFAULT false,

				PRIMARY KEY (client_id)
			)
		`),

		// §7.8: an API key gains scopes, expiry and creator. NULL in each is a
		// legacy key, which keeps its creator's whole authority and never expires.
		// Catalog-only changes, but every API key request reads this table and queues
		// behind ADD COLUMN's lock, so its wait is bounded. A timeout fails
		// `db migrate` with nothing applied, and running it again resumes here.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE account_api_key
				ADD COLUMN scopes jsonb NULL,
				ADD COLUMN expire_time timestamp NULL,
				ADD COLUMN creator_user_id uuid NULL
		`),

		// §7.4: the key a code descends from, NULL for a code a key had no part in,
		// and whether a limited sign-in (session/limited_sign_in.go) or a team's IdP's
		// (session/team_sign_in.go) made it, NULL for no. Bounded as above.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE auth_code
				ADD COLUMN api_key_id uuid NULL,
				ADD COLUMN limited bool NULL,
				ADD COLUMN team_sso bool NULL
		`),
		// removing a key deletes its codes (§2.8 api-11)
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS auth_code_api_key_id`,
			`CREATE INDEX CONCURRENTLY auth_code_api_key_id ON auth_code (api_key_id) WHERE api_key_id IS NOT NULL`,
			`CREATE INDEX auth_code_api_key_id ON auth_code (api_key_id) WHERE api_key_id IS NOT NULL`,
		),

		// The competition's source guards admit the ten live repositories, or
		// those ten with sidecar and operator-core (QD-128, QD-752, QD-1393). The
		// release running when this applies sends ten and keeps passing; the
		// release that links MG0 may send either. It replaces two functions in
		// place and takes no table lock. Requiring the twelve is a cleanup
		// migration for after that release is deployed, and is in no group.
		newSqlMigration(competitionSidecarSourceMigration()),

		// the group's marker (SidecarMg0Linked); it changes nothing
		newCodeMigration(sidecarMg0MigrationId, func(ctx context.Context) {}),
	}
}

// MG1 (§19.7): what M1 first reads ungated.
func sidecarMg1Migrations() []any {
	return slices.Concat(
		sidecarMg1CoreMigrations(),
		sidecarMg1TeamMigrations(),
		sidecarMg1LeaseMigrations(),
		sidecarMg1QuotaMigrations(),
		[]any{
			// the group's marker (SidecarMg1Linked); it changes nothing
			newCodeMigration(sidecarMg1MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG1's §5 part: sidecar_identity and sidecar_identity_binding (CORE-M1-06).
func sidecarMg1CoreMigrations() []any {
	return []any{
		// §5.15's durable identity (§2.8 api-5): one row per sidecar_id, never
		// reaped, deleted only with its network. No foreign key to
		// network_client, whose rows the reaper removes. status is active or
		// revoked, a candidate a client verifies against the config (§5.6).
		// storage_holder_n is set on a device that had the network's own
		// storage since its first move, and the highest of a network is on the
		// one that has it; storage_enclave_id beside it names the enclave whose
		// start it is (model/network_client_remove_signed_storage.go).
		newSqlMigration(`
			CREATE TABLE sidecar_identity (
				sidecar_id uuid NOT NULL,
				network_id uuid NOT NULL,
				identity_public_key bytea NOT NULL,
				identity_alg varchar(16) NOT NULL,
				status varchar(16) NOT NULL,
				create_time timestamp NOT NULL,
				revoke_time timestamp NULL,
				storage_holder_n bigint NULL,
				storage_enclave_id uuid NULL,

				PRIMARY KEY (sidecar_id)
			)
		`),
		// a network's deletion finds its identities here
		newSqlMigration(`
			CREATE INDEX sidecar_identity_network_id ON sidecar_identity (network_id, sidecar_id)
		`),
		// §5.15's append-only bindings: one row per client generation, the
		// wrapper's bytes kept verbatim in signatures, since the other columns
		// cannot rebuild them (plan-CORE-binding-wire #1). Never reaped.
		// device_client_id and session_id name whose sign-in the client lives
		// on, its app's own client and the sign-in's session, so that a removal
		// ends that sign-in also once the client's own row is reaped (owner
		// decision 1592). Both are NULL for a client of no person's sign-in: a
		// tagged or ephemeral one, one that came by an auth key, a sidecar's
		// child. session_id follows its client to a later sign-in, the one
		// column here that changes.
		// With it, for a network whose log a store of its own holds
		// (model/sidecar_let_in_model.go): which of its people's devices its
		// devices let in, how (first, device, waited or log) and by whose
		// signature, the public halves of those devices' presence keys, and
		// the log's positions of the newest removal that parked one, of the
		// newest confirmation of it, of its own person's newest yes and of what
		// last ended that.
		newSqlMigration(`
			CREATE TABLE sidecar_identity_binding (
				sidecar_id uuid NOT NULL,
				generation bigint NOT NULL,
				client_id uuid NOT NULL,
				client_public_key bytea NOT NULL,
				signatures bytea NOT NULL,
				create_time timestamp NOT NULL,
				device_client_id uuid NULL,
				session_id uuid NULL,

				PRIMARY KEY (sidecar_id, generation)
			);
			CREATE TABLE sidecar_let_in (
				sidecar_id uuid NOT NULL,
				network_id uuid NOT NULL,
				user_id uuid NOT NULL,
				way varchar(16) NOT NULL,
				signer_sidecar_id uuid NULL,
				browser boolean NOT NULL,
				let_in_time timestamp NOT NULL,
				park_n bigint NOT NULL DEFAULT 0,
				park_time timestamp NULL,
				confirm_n bigint NOT NULL DEFAULT 0,
				confirm_signer_sidecar_id uuid NULL,
				consented boolean NOT NULL DEFAULT false,
				limited boolean NULL,
				limited_n bigint NOT NULL DEFAULT 0,
				consent_n bigint NOT NULL DEFAULT 0,
				consent_end_n bigint NOT NULL DEFAULT 0,

				PRIMARY KEY (sidecar_id)
			);
			CREATE INDEX sidecar_let_in_network_id_user_id ON sidecar_let_in (network_id, user_id);
			CREATE TABLE sidecar_enclave_let_in (
				sidecar_id uuid NOT NULL,
				network_id uuid NOT NULL,
				member_id uuid NOT NULL,
				signer_sidecar_id uuid NOT NULL,
				let_in_time timestamp NOT NULL,
				not_after timestamp NOT NULL,

				PRIMARY KEY (sidecar_id)
			);
			CREATE INDEX sidecar_enclave_let_in_network_id ON sidecar_enclave_let_in (network_id);
			CREATE TABLE sidecar_presence_key (
				sidecar_id uuid NOT NULL,
				key_id bytea NOT NULL,
				key_alg integer NOT NULL,
				public_key bytea NOT NULL,
				not_after timestamp NOT NULL,
				create_time timestamp NOT NULL,
				revoke_time timestamp NULL,

				PRIMARY KEY (sidecar_id, key_id)
			)
		`),
		// a client binds once, whatever its sidecar_id (plan-CORE-binding-wire #2)
		newSqlMigration(`
			CREATE UNIQUE INDEX sidecar_identity_binding_client_id ON sidecar_identity_binding (client_id)
		`),
	}
}

// MG1's §7 part: auth keys, the admin event log and admin_token_use (TEAM's
// tasks).
func sidecarMg1TeamMigrations() []any {
	return []any{
		// §7.8's auth keys (§2.8 api-11): the bearer ur-authkey-<id>-<secret> is
		// stored as the SHA-256 of its secret, never in the clear. tag_ids holds
		// the opaque ids of §7.9's tags, never names. sealed_name is the name a
		// person gave the key, sealed on their device, which the server can't
		// read; empty for none. A row goes when its key is
		// revoked, or once it expires (the hourly account expiry), so it lives at
		// most the 90 days a key may.
		newSqlMigration(`
			CREATE TABLE network_auth_key (
				auth_key_id uuid NOT NULL,
				network_id uuid NOT NULL,
				secret_sha256 bytea NOT NULL,
				creator_user_id uuid NOT NULL,
				tag_ids bytea[] NOT NULL DEFAULT '{}',
				create_time timestamp NOT NULL,
				expire_time timestamp NOT NULL,
				max_uses integer NOT NULL,
				use_count integer NOT NULL DEFAULT 0,
				ephemeral bool NOT NULL DEFAULT false,
				pre_approved bool NOT NULL DEFAULT false,
				sealed_name bytea NOT NULL DEFAULT '',

				PRIMARY KEY (auth_key_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_auth_key_network_id ON network_auth_key (network_id, auth_key_id)
		`),
		newSqlMigration(`
			CREATE INDEX network_auth_key_expire_time ON network_auth_key (expire_time)
		`),

		// §7.11's admin event log (§2.8 api-8): one hash chain per network, seq
		// and the chain assigned under a per-network lock, with opaque ids only
		// and no client address. Kept 400 days by the taskworker's sweep.
		newSqlMigration(`
			CREATE TABLE network_admin_event (
				network_id uuid NOT NULL,
				seq bigint NOT NULL,
				event_time timestamp NOT NULL,
				actor_kind varchar(16) NOT NULL,
				actor_id uuid NULL,
				action varchar(64) NOT NULL,
				target_kind varchar(16) NOT NULL,
				target_id uuid NULL,
				result varchar(32) NOT NULL,
				request_id uuid NULL,
				prev_sha256 bytea NOT NULL,
				chain_sha256 bytea NOT NULL,

				PRIMARY KEY (network_id, seq)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_admin_event_event_time ON network_admin_event (event_time)
		`),
		// an entry's §7.10 effects run once: their event carries the log
		// entry's own id as its request id, which the next run looks up
		// (model/config_log_effects.go)
		newSqlMigration(`
			CREATE INDEX network_admin_event_request_id ON network_admin_event (network_id, request_id)
		`),

		// §7.8's one-command admin tokens (§2.8 api-11): each token's jti spent
		// once, in its command's own transaction, with the command's digest and
		// the answer a retry of the same jti gets. A row goes two hours after its
		// use, which is at least an hour past its token's exp, since a token
		// lives an hour and is used within it.
		newSqlMigration(`
			CREATE TABLE admin_token_use (
				jti varchar(64) NOT NULL,
				member_id uuid NOT NULL,
				cmd varchar(64) NOT NULL,
				result bytea NULL,
				use_time timestamp NOT NULL,

				PRIMARY KEY (jti)
			)
		`),
		newSqlMigration(`
			CREATE INDEX admin_token_use_use_time ON admin_token_use (use_time)
		`),

		// §7.4's fallback key (plan-TEAM-enroll-client-key; §2.8 api-4): the
		// Ed25519 public key POST /network/enroll names, 32 bytes, written once
		// at the mint and deleted with its client. A strict_exp bearer with no
		// identity binding proves this key. Catalog-only, bounded as MG0's are.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_client_owner ADD COLUMN client_public_key bytea NULL
		`),
	}
}

// MG1's §18 part: network_client_lease (TEAM-M1-10).
func sidecarMg1LeaseMigrations() []any {
	return []any{
		// §18.8's lease (§2.8 api-4): one row per ephemeral client, inserted at
		// its mint with the SHA-256 of the close capability the mint returns
		// once, and deleted with its client. A poll writes seen_time at most once
		// per 300 s. The reap reads rows in seen_time order past its threshold,
		// and POST /sidecar/close finds a row by its capability's hash.
		newSqlMigration(`
			CREATE TABLE network_client_lease (
				client_id uuid NOT NULL,
				seen_time timestamp NOT NULL,
				close_sha256 bytea NOT NULL,

				PRIMARY KEY (client_id)
			)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_client_lease_close_sha256 ON network_client_lease (close_sha256)
		`),
		newSqlMigration(`
			CREATE INDEX network_client_lease_seen_time ON network_client_lease (seen_time, client_id)
		`),
	}
}

// MG1's §20 part: network_sidecar_limit (QUOTA's tasks).
func sidecarMg1QuotaMigrations() []any {
	return []any{
		// §20.5's overrides (§2.8 api-13): a row raises one of a network's
		// limits (ops) or tightens it (§21), by the limit_key QuotaLimits and
		// QuotaRefusal carry, with a reason citing the ops change or the §21
		// case. A row lives until it is lifted, and goes with its network.
		// Readers take the whole table in one snapshot (NetworkSidecarLimits),
		// so it needs no index past its key.
		newSqlMigration(`
			CREATE TABLE network_sidecar_limit (
				network_id uuid NOT NULL,
				limit_key varchar(64) NOT NULL,
				limit_value bigint NOT NULL,
				reason varchar(256) NOT NULL,

				PRIMARY KEY (network_id, limit_key)
			)
		`),
	}
}

// MG2 (§19.7): what M2 first reads ungated.
func sidecarMg2Migrations() []any {
	return slices.Concat(
		sidecarMg2AclMigrations(),
		sidecarMg2DnsMigrations(),
		sidecarMg2QuotaMigrations(),
		sidecarMg2GraceWarningMigrations(),
		[]any{
			// A paid renewal keeps one hand-back receipt while its hosted log is paused.
			newSqlMigration(`
				SET LOCAL lock_timeout = '2s';
				CREATE TABLE network_config_handback (
					network_id uuid PRIMARY KEY REFERENCES network_acl_head(network_id) ON DELETE CASCADE,
					handback_id uuid NOT NULL,
					base_version bigint NOT NULL,
					base_chain bytea NOT NULL,
					request_sha256 bytea NULL,
					config_version bigint NULL,
					adopted_version bigint NULL,
					adopted_chain bytea NULL
				)
			`),
			// Owner decision 1188: the networks whose log api holds, whatever their plan, and when the person moved it
			// home (model/network_log_hosted.go). NULL is not yet: the log stays, and no grace starts. The row can come
			// before the network's head, so it references none; it goes with the head, in the same transaction.
			// owed_removals names the statements and ticks that were appended here, may remove a device, and whose
			// effects are owed: only an entry named here ends a sign-in, so none does that is read again or came from
			// elsewhere (model/network_log_removal.go; owner decision 1592).
			newSqlMigration(`
				CREATE TABLE network_log_hosted (
					network_id uuid PRIMARY KEY,
					hosted_time timestamp NOT NULL,
					moved_time timestamp NULL,
					owed_removals bytea[] NOT NULL DEFAULT '{}'
				)
			`),
			// Nothing reads or writes this. It was the switch of the rule that a network whose plan keeps its own storage
			// keeps its log itself, which holds from the first start since owner decision 1493
			// (model/network_log_hosted.go).
			newSqlMigration(`
				CREATE TABLE network_log_rule (
					rule_id smallint PRIMARY KEY CHECK (rule_id = 1),
					own_storage_time timestamp NULL
				);
				INSERT INTO network_log_rule (rule_id) VALUES (1)
			`),
			// Owner decision 1322: the move of a network's log from the device that holds it to our servers, one row a
			// network (model/network_log_arrival.go): 1 reserved, 2 writing, 3 adopted, 4 ended. The row of a move
			// that was given up before its reservation came names no device and no tip. It goes with the head.
			newSqlMigration(`
				CREATE TABLE network_log_arrival (
					network_id uuid PRIMARY KEY,
					move_id uuid NOT NULL,
					state smallint NOT NULL CHECK (state BETWEEN 1 AND 4),
					sidecar_id uuid NULL,
					genesis_sha256 bytea NULL,
					version bigint NULL,
					chain bytea NULL,
					state_time timestamp NOT NULL
				)
			`),
			// How far the storage of each device has moved, as that device last told it: counts and sizes alone, never a
			// repo's name or id (model/network_storage_move.go). It goes 30 days after the move is done, or with the
			// network.
			newSqlMigration(`
				CREATE TABLE network_storage_move (
					network_id uuid NOT NULL,
					sidecar_id uuid NOT NULL,
					client_id uuid NOT NULL,
					move_id uuid NOT NULL,
					state varchar(16) NOT NULL,
					waits_for varchar(16) NOT NULL,
					home boolean NOT NULL DEFAULT false,
					repo_count bigint NOT NULL,
					moved_repo_count bigint NOT NULL,
					byte_count bigint NOT NULL,
					moved_byte_count bigint NOT NULL,
					heard_time timestamp NOT NULL,
					done_time timestamp NULL,

					PRIMARY KEY (network_id, sidecar_id)
				)
			`),
			newSqlMigration(`
				CREATE INDEX network_storage_move_done_time ON network_storage_move (done_time)
				WHERE done_time IS NOT NULL
			`),
			// When a payment of the network last came from inside the EEA and the UK and when from outside, never which
			// country (model/network_billed_region.go). It goes with the network.
			newSqlMigration(`
				CREATE TABLE network_billed_region (
					network_id uuid PRIMARY KEY,
					inside_time timestamp NULL,
					outside_time timestamp NULL
				)
			`),
			// the group's marker (SidecarMg2Linked); it changes nothing
			newCodeMigration(sidecarMg2MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG2's §8 part: network_acl_head, network_acl_ack and
// network_client.acl_subject_client_id, which turns NOT NULL only through a
// validated NOT VALID check (ACL's tasks).
func sidecarMg2AclMigrations() []any {
	return []any{
		// §8.17's head (§2.8 api-7): each network with a config repo, its newest
		// verified log position n and chain digest A_n, and whether its rows
		// hold a document. api's append path and §19.10's restore raise it and
		// nothing lowers it; it goes with its network. A network with no row
		// costs the contract gate one map miss (R-ACL-8).
		newSqlMigration(`
			CREATE TABLE network_acl_head (
				network_id uuid NOT NULL,
				version bigint NOT NULL,
				chain bytea NOT NULL,
				has_document bool NOT NULL DEFAULT false,

				PRIMARY KEY (network_id)
			)
		`),
		// §8.9's acks (§2.8 api-15): the newest projection version each client
		// applied and when, one row per client however chatty its network,
		// kept 7 days by the taskworker's sweep and in no dump (§19.6).
		newSqlMigration(`
			CREATE TABLE network_acl_ack (
				client_id uuid NOT NULL,
				version bigint NOT NULL,
				ack_time timestamp NOT NULL,

				PRIMARY KEY (client_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_acl_ack_ack_time ON network_acl_ack (ack_time)
		`),
		// D-ACL-3: each client's subject, written once at creation in the
		// insert's own statement. Nullable until a backfill and a validated NOT
		// VALID check (§19.7), and until then NULL means itself for a top-level
		// client, else its source client's subject. Catalog-only, but every
		// client request reads this table and queues behind ADD COLUMN's lock,
		// so its wait is bounded as MG0's are.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_client ADD COLUMN acl_subject_client_id uuid NULL
		`),
	}
}

// MG2's §12 part: dns_label alone, moved from MG5 by plan-DNS-labels-before-m5
// so labels exist from M2 (DNS-M5-09, DNS-M5-10). Every column is one of §2.8
// api-2's: the opaque label or opt-in alias, its network, kind and state, when
// the state last changed, which starts a retiring name's 90 days (D-DNS-10),
// and the dns serial of its last change the label map shows (DnsLabelMapSince),
// zero until its zone exists. A row is never deleted and never reassigned:
// labels and aliases share the key (root, label) in every state, so no name a
// row holds can be claimed again (I-14). A restore's CT replay inserts names
// with no network (§12.5). kind and state are varchar, never ENUM. Nothing reads
// it unless the binary links MG2 (server.SidecarMg2Linked).
func sidecarMg2DnsMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE dns_label (
				root varchar(256) NOT NULL,
				label varchar(63) NOT NULL,
				network_id uuid NULL,
				kind varchar(16) NOT NULL,
				state varchar(16) NOT NULL,
				state_time timestamp NOT NULL,
				change_serial bigint NOT NULL DEFAULT 0,

				PRIMARY KEY (root, label)
			)
		`),
		// a network's names: its label in each root, its alias, and a deletion's
		// tombstones
		newSqlMigration(`
			CREATE INDEX dns_label_network_id ON dns_label (network_id, root, kind) WHERE network_id IS NOT NULL
		`),
		// the label map's deltas, which tlsedge reads every 5 s
		// (plan-TLS-edge-data-source)
		newSqlMigration(`
			CREATE INDEX dns_label_change_serial ON dns_label (root, change_serial)
		`),
		// a name held in any root, which a rename and an alias claim refuse
		newSqlMigration(`
			CREATE INDEX dns_label_label ON dns_label (label)
		`),
	}
}

// MG2's §20 part: network_quota_state, network_service_usage,
// service_debit_journal and service_usage_batch (QUOTA's tasks). Every column is
// one of §20.14's and §2.8 api-13's. Nothing a running release reads or writes:
// the one change to an existing table is service_debit_journal's delete guard on
// transfer_balance, which refuses nothing while the journal is empty
// (db_service_debit_journal.go).
func sidecarMg2QuotaMigrations() []any {
	return []any{
		// §20.7's stored count and §20.6's spent mark, one row per network
		// that has had either, until the network is deleted
		newSqlMigration(`
			CREATE TABLE network_quota_state (
				network_id uuid NOT NULL,
				stored_byte_count bigint NOT NULL DEFAULT 0,
				storage_over bool NOT NULL DEFAULT false,
				spent_time timestamp NULL,

				PRIMARY KEY (network_id)
			)
		`),
		// OverLimit's read every 5 s: only the networks over their storage
		// limit or spent
		newSqlMigration(`
			CREATE INDEX network_quota_state_over_limit ON network_quota_state (network_id) WHERE storage_over OR spent_time IS NOT NULL
		`),
		// D-QUOTA-8's daily usage per network and meter, quantity in the
		// meter's unit (bytes for a transfer meter), kept 13 months
		newSqlMigration(`
			CREATE TABLE network_service_usage (
				network_id uuid NOT NULL,
				usage_day date NOT NULL,
				meter varchar(32) NOT NULL,
				quantity bigint NOT NULL DEFAULT 0,

				PRIMARY KEY (network_id, usage_day, meter)
			)
		`),
		// the 13 months' retention sweeps by day
		newSqlMigration(`
			CREATE INDEX network_service_usage_usage_day ON network_service_usage (usage_day)
		`),
		// §20.6's debits without payout: a row per (balance, usage), applied
		// by the flush and deleted once its Redis token is released. No
		// network or time column; batch_id is NULL for a relayed contract's
		// row, whose usage_id is its contract_id
		newSqlMigration(`
			CREATE TABLE service_debit_journal (
				usage_id uuid NOT NULL,
				balance_id uuid NOT NULL,
				meter varchar(32) NOT NULL,
				debit_byte_count bigint NOT NULL CHECK (debit_byte_count >= 0),
				batch_id uuid NULL,
				applied bool NOT NULL DEFAULT false,

				PRIMARY KEY (balance_id, usage_id)
			)
		`),
		// the flush's 16 shards, each a page by balance key: the shard is
		// transfer_debit_journal's CHECK, computed, since this journal has no
		// shard column
		newSqlMigration(`
			CREATE INDEX service_debit_journal_shard ON service_debit_journal ((get_byte(uuid_send(balance_id), 15) % 16), balance_id, usage_id)
		`),
		// §20.6's batches applied, by id, each producer's retry identity,
		// kept 24 h
		newSqlMigration(`
			CREATE TABLE service_usage_batch (
				batch_id uuid NOT NULL,
				producer varchar(32) NOT NULL,
				window_start timestamp NOT NULL,
				applied_time timestamp NOT NULL,

				PRIMARY KEY (batch_id)
			)
		`),
		// the 24 h retention sweeps by applied time
		newSqlMigration(`
			CREATE INDEX service_usage_batch_applied_time ON service_usage_batch (applied_time)
		`),
		// a balance with journal rows is never deleted
		newSqlMigration(serviceDebitJournalGuardSql),
		// §20.7's downgrade grace (owner decision 816; storage-tiers-server): the
		// kind of a fall to Community, lapse or chosen, NULL until the market
		// gives it, and when its hosted copies are deleted, both NULL outside a
		// grace. Additive and nullable, with the lock wait bounded
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_quota_state ADD COLUMN grace_kind varchar(8) NULL
		`),
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_quota_state ADD COLUMN grace_end_time timestamp NULL
		`),
		// the over-limit read and the grace pass take only the networks in a
		// grace, by their end
		newSqlMigration(`
			CREATE INDEX network_quota_state_grace_end ON network_quota_state (grace_end_time, network_id) WHERE grace_end_time IS NOT NULL
		`),
	}
}

// MG2's grace warning part (storage-grace-pass; §19.4's downgrade grace; owner decision 816): the grace pass's
// warnings, sent from the longest lead down, one a run, so the grace holds the shortest lead sent so far and when it
// went out. A lead is sent once across restarts and the outbox's 7-day retention, and the deletion waits until every
// lead was sent and the last had its lead's time. Both NULL until a warning goes out, and cleared with the grace.
// Additive and nullable, with the lock wait bounded.
func sidecarMg2GraceWarningMigrations() []any {
	return []any{
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_quota_state ADD COLUMN grace_warned_lead_days integer NULL
		`),
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_quota_state ADD COLUMN grace_warned_time timestamp NULL
		`),
		// The Pro plan change has no balance fall to read. Its first pass remains the deletion key even when
		// a late warning moves the end (QD-1933).
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_quota_state ADD COLUMN grace_change_time timestamp NULL
		`),
		// Why a lapse's paid tier ended, kept only for a failed payment, so the apps can name it (§20.7's grace_reason).
		// NULL is every other reason and one not known.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_quota_state ADD COLUMN grace_reason varchar(16) NULL
		`),
	}
}

// MG5 (§19.7): what M5 first reads ungated. MG3 and MG4 create nothing.
func sidecarMg5Migrations() []any {
	return slices.Concat(
		sidecarMg5DnsMigrations(),
		sidecarMg5TlsMigrations(),
		sidecarMg5SmtpMigrations(),
		sidecarMg5ApprovalMigrations(),
		sidecarMg5AbuseMigrations(),
		[]any{
			// the group's marker (SidecarMg5Linked); it changes nothing
			newCodeMigration(sidecarMg5MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG5's §12 part: dns_* and network_dns_* (DNS-M5-09), M6's custom-host tables
// included, since a registered group never changes (D-OPS-6). Every column is
// one of §2.8 dns-1's: records, their kinds and bookkeeping times, serials, the
// journal of diffs, zone suspensions, the custom-host map and each lb
// interface's report. No column holds a client address or a query (I-13), and
// kinds and states are varchar, never ENUM. A serial is a bigint (plan reading
// 4), whose low 32 bits the SOA carries. dns_label is MG2's
// (plan-DNS-labels-before-m5). network_dns_host_suspension waits for §2.8's v9 rows (plan-DNS-metadata-
// rows), which §22.7's guard needs before a table is created; until then a
// restore's posted diffs and lists ride dns_root, the restore's incident record
// v8 names, and a host suspension is a withheld owner's row in
// network_dns_record. dns_restore_incident, which dns-1's v10 store names,
// holds the CT replay's reclaimable names and leaves (DNS-M5-16).
// Nothing reads these tables unless the binary links MG5
// (server.SidecarMg5Linked).
func sidecarMg5DnsMigrations() []any {
	return []any{
		// one row a root (D-DNS-1). serial is the last committed write's or
		// restore's, and only §12.6's one write path raises it, under this row's
		// lock. apex_version is <root>'s own records' version and
		// custom_host_map_version the custom-host map's (plan readings 3 and 9),
		// both serials. reload_diffs holds the diffs edges post after a reload
		// across a restore, kept for the restore step's lists, and restore_lists
		// those lists (DNS-M5-15): each changed RRset by incident, network, owner
		// and type, flagged for an open §21 case, kept 400 days.
		newSqlMigration(`
			CREATE TABLE dns_root (
				root varchar(256) NOT NULL,
				serial bigint NOT NULL DEFAULT 0,
				restore_serial bigint NOT NULL DEFAULT 0,
				restoring bool NOT NULL DEFAULT false,
				restore_incident_id uuid NULL,
				apex_version bigint NOT NULL DEFAULT 0,
				custom_host_map_version bigint NOT NULL DEFAULT 0,
				reload_diffs jsonb NOT NULL DEFAULT '[]',
				restore_lists jsonb NOT NULL DEFAULT '[]',

				PRIMARY KEY (root)
			)
		`),
		newSqlMigration(`
			CREATE TABLE dns_canary_verdict (
				root varchar(256) NOT NULL, source varchar(16) NOT NULL,
				serial bigint NOT NULL, ok bool NOT NULL, report_time timestamp NOT NULL,
				PRIMARY KEY (root, source)
			)
		`),
		newSqlMigration(`
			CREATE TABLE dns_ns (
				root varchar(256) NOT NULL, ns varchar(64) NOT NULL, state varchar(16) NOT NULL,
				stopped_time timestamp NULL, reason varchar(64) NULL,
				PRIMARY KEY (root, ns)
			)
		`),
		// a network's zone in a root (plan reading 2: per-network state, not a
		// DNS zone): its version, the serial of its last write (reading 3), and
		// the state §12.7's system records are a function of. A zone suspension
		// (§12.9) is its reason and until.
		newSqlMigration(`
			CREATE TABLE network_dns_zone (
				root varchar(256) NOT NULL,
				network_id uuid NOT NULL,
				version bigint NOT NULL DEFAULT 0,
				create_time timestamp NOT NULL,
				edge_wildcard bool NOT NULL DEFAULT false,
				edge_apex bool NOT NULL DEFAULT false,
				mail bool NOT NULL DEFAULT false,
				suspend_reason varchar(64) NULL,
				suspend_until timestamp NULL,

				PRIMARY KEY (root, network_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_dns_zone_network_id ON network_dns_zone (network_id)
		`),
		newSqlMigration(`
			CREATE INDEX network_dns_zone_suspend_until ON network_dns_zone (suspend_until) WHERE suspend_until IS NOT NULL
		`),
		// every RRset of a root, one row each (owner, type), with no network for
		// <root>'s own. rdata is presentation form, one value a record, empty on
		// copy, edge, router and withheld rows. A challenge or canary expires at
		// expire_time, and a suspension withholds a row (withheld_time) from the
		// journal and every snapshot while keeping it for Restore (§12.9).
		newSqlMigration(`
			CREATE TABLE network_dns_record (
				root varchar(256) NOT NULL,
				owner varchar(256) NOT NULL,
				rrtype integer NOT NULL,
				network_id uuid NULL,
				kind varchar(16) NOT NULL,
				ttl bigint NOT NULL,
				rdata text[] NOT NULL DEFAULT '{}',
				create_time timestamp NOT NULL,
				expire_time timestamp NULL,
				withheld_time timestamp NULL,

				PRIMARY KEY (root, owner, rrtype)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_dns_record_network_id ON network_dns_record (network_id, root) WHERE network_id IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_dns_record_expire_time ON network_dns_record (expire_time) WHERE expire_time IS NOT NULL
		`),
		// one row a serial: the write's diff as the feed carries it (wire.go's
		// DnsJournalRow), kept 7 days (§12.14). A restore's jump has no row.
		newSqlMigration(`
			CREATE TABLE dns_zone_journal (
				root varchar(256) NOT NULL,
				serial bigint NOT NULL,
				network_id uuid NULL,
				commit_time timestamp NOT NULL,
				format integer NOT NULL,
				diff jsonb NOT NULL,

				PRIMARY KEY (root, serial)
			)
		`),
		newSqlMigration(`
			CREATE INDEX dns_zone_journal_commit_time ON dns_zone_journal (commit_time)
		`),
		// a network's writes by time, for §12.7's hourly caps
		newSqlMigration(`
			CREATE INDEX dns_zone_journal_network_id ON dns_zone_journal (network_id, commit_time) WHERE network_id IS NOT NULL
		`),
		// M6's custom hosts (§12.8, §13.4): a customer's <host>.<domain>, or an
		// apex <domain>, mapped to a host owner of the network, with its state,
		// CAA mode, chain check, the map version that last changed it and when
		// every interface was current for it. state is pending (a strong-mode
		// host until certs' checks pass), active (in the map, routed by
		// tlsedge) or withheld (QD-840): a web host a downgrade took out of the
		// map and routing after §20.7's 14 days, its row kept for a renewal's
		// release. varchar, so a value is a code change and no migration.
		newSqlMigration(`
			CREATE TABLE network_dns_custom_host (
				host varchar(256) NOT NULL,
				root varchar(256) NOT NULL,
				network_id uuid NOT NULL,
				owner varchar(256) NOT NULL,
				state varchar(16) NOT NULL,
				caa_mode varchar(16) NOT NULL,
				effective_caa_chain_ok bool NOT NULL DEFAULT false,
				map_version bigint NOT NULL DEFAULT 0,
				ready_time timestamp NULL,
				create_time timestamp NOT NULL,

				PRIMARY KEY (host)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_dns_custom_host_network_id ON network_dns_custom_host (network_id)
		`),
		// the custom-host map's versions, kept 7 days (§12.14)
		newSqlMigration(`
			CREATE TABLE dns_custom_host_map (
				version bigint NOT NULL,
				digest bytea NOT NULL,
				create_time timestamp NOT NULL,

				PRIMARY KEY (version)
			)
		`),
		newSqlMigration(`
			CREATE INDEX dns_custom_host_map_create_time ON dns_custom_host_map (create_time)
		`),
		// each lb interface's report: the version it loaded, its digest and nginx
		// master, when it last polled, the last version a route probe passed and
		// when, and each added host's latest probe result, kept while the
		// interface is in the lb inventory (§12.14)
		newSqlMigration(`
			CREATE TABLE dns_custom_host_map_applied (
				interface_name varchar(128) NOT NULL,
				reported_version bigint NOT NULL DEFAULT 0,
				digest bytea NULL,
				nginx_master varchar(64) NULL,
				poll_time timestamp NULL,
				probe_version bigint NOT NULL DEFAULT 0,
				probe_time timestamp NULL,
				host_probes jsonb NOT NULL DEFAULT '{}',

				PRIMARY KEY (interface_name)
			)
		`),
		// a restore's incident record of the CT replay (DNS-M5-16; §12.5,
		// §19.10's labels step; plan-DNS-metadata-rows #2, in dns-1's v10
		// store and sees): each name the replay found logged and dns_label
		// lacked, with the SHA-256 of each logged leaf naming it, which a
		// label reclaim's certificate must be. Kept 400 days with the
		// restore's lists (dns-1).
		newSqlMigration(`
			CREATE TABLE dns_restore_incident (
				root varchar(256) NOT NULL,
				incident_id uuid NOT NULL,
				name varchar(63) NOT NULL,
				leaf_sha256 bytea NOT NULL,
				record_time timestamp NOT NULL,

				PRIMARY KEY (root, incident_id, name, leaf_sha256)
			)
		`),
		newSqlMigration(`
			CREATE INDEX dns_restore_incident_record_time ON dns_restore_incident (record_time)
		`),
		// the labels of deleted Burner addresses a device had DNS refuse mail at (§15.9; DESIGN-THIRD-PASS.md entry 5,
		// part G), one row a device: which device, when, and when another took it back because the address is not
		// deleted. The refusal itself is the null MX in network_dns_record. A row stays while its network stands, since a
		// device whose burn was taken back never burns the label again.
		newSqlMigration(`
			CREATE TABLE network_dns_burned_label (
				network_id uuid NOT NULL,
				label varchar(63) NOT NULL,
				sidecar_id uuid NOT NULL,
				burn_time timestamp NOT NULL,
				taken_back_time timestamp NULL,

				PRIMARY KEY (network_id, label, sidecar_id)
			)
		`),
	}
}

// MG5's §13 part: network_tls_* and tls_connection_*, the hourly partitioned
// record among them (TLS-M5-12), and the signing-in client and the sealed
// charge grant an edge login's oauth_authorization_code carries (owner
// decisions 811, 812). Every column is one of §2.8's cert-1, tls-3, tls-4,
// tls-5 or api-11 (I-18); states and reasons are varchar, never ENUM. No column
// holds a client address (I-13): a visitor shows only as tls-3's keyed hash,
// and a charge grant's /64 or /32 only sealed under its own code. Nothing reads
// these tables or columns unless the binary links MG5
// (server.SidecarMg5Linked).
func sidecarMg5TlsMigrations() []any {
	return []any{
		// §13.8's orders and certificates (cert-1), written before an order
		// reaches a CA and kept 30 days past expiry, revocation or failure. An
		// order's time is its cert_id's, which certs mints. ca, account_uri and
		// profile are set when an order reaches a CA; serial and the validity
		// when it issues; the ARI window when the CA gives one.
		// successor_cert_id names the row that took over. state_time is when
		// the row came to its state, set at its writing and with every change
		// of state: a revoked or failed row's 30 days count from it (QD-742).
		// chain holds the chain a CA issued, or a Team custom domain's
		// registered one (v1), each certificate's DER, leaf first, and is NULL
		// before the row has one and again 30 days past the certificate's
		// expiry or revocation. revocation_reason is what the CA is to be told,
		// RFC 5280's name, held only while state is revoking (QD-741). csr is
		// NULL only on a registered chain no request preceded.
		newSqlMigration(`
			CREATE TABLE network_tls_cert (
				cert_id uuid NOT NULL,
				network_id uuid NOT NULL,
				client_id uuid NOT NULL,
				sidecar_id uuid NOT NULL,
				identifier_set_sha256 bytea NOT NULL,
				spki_sha256 bytea NOT NULL,
				attestation bytea NOT NULL,
				csr bytea NULL,
				ca varchar(32) NULL,
				account_uri varchar(1024) NULL,
				profile varchar(64) NULL,
				serial varchar(64) NULL,
				not_before timestamp NULL,
				not_after timestamp NULL,
				ari_window_start timestamp NULL,
				ari_window_end timestamp NULL,
				state varchar(16) NOT NULL,
				state_time timestamp NOT NULL,
				successor_cert_id uuid NULL,
				chain bytea[] NULL,
				revocation_reason varchar(32) NULL,

				PRIMARY KEY (cert_id)
			)
		`),
		// GET /tls/certs: one network's rows
		newSqlMigration(`
			CREATE INDEX network_tls_cert_network_id ON network_tls_cert (network_id, cert_id)
		`),
		// a set's history: §13.8's 5 per 7 days, and the new-set test
		newSqlMigration(`
			CREATE INDEX network_tls_cert_identifier_set ON network_tls_cert (identifier_set_sha256, cert_id)
		`),
		// certs' queue and the rows its chains still owe a step
		newSqlMigration(`
			CREATE INDEX network_tls_cert_active ON network_tls_cert (state, cert_id) WHERE state IN ('queued', 'ordering', 'waiting_dns', 'revoking')
		`),
		// the revocation sweep's removed and revoked sidecars (I-15)
		newSqlMigration(`
			CREATE INDEX network_tls_cert_sidecar_id ON network_tls_cert (sidecar_id, cert_id)
		`),
		// expiry and the 30-day purge
		newSqlMigration(`
			CREATE INDEX network_tls_cert_not_after ON network_tls_cert (not_after) WHERE not_after IS NOT NULL
		`),
		// the purge of revoked and failed rows, 30 days past their state's time
		newSqlMigration(`
			CREATE INDEX network_tls_cert_ended ON network_tls_cert (state_time) WHERE state IN ('revoked', 'failed')
		`),
		// a replaced certificate, by its serial within its network
		newSqlMigration(`
			CREATE INDEX network_tls_cert_serial ON network_tls_cert (network_id, serial) WHERE serial IS NOT NULL
		`),
		// a CA's budget, rebuilt from its rows when its Redis key is lost
		newSqlMigration(`
			CREATE INDEX network_tls_cert_ca ON network_tls_cert (ca, cert_id) WHERE ca IS NOT NULL
		`),
		// each URnetwork-zone name's failure backoff at a CA (cert-1; QD-857):
		// failure_count is the name's failed authorizations at ca since its
		// last success there, and no order for it goes there before
		// next_order_time. A success there deletes the row, and the purge
		// takes it 8 days, a setting, past next_order_time.
		newSqlMigration(`
			CREATE TABLE network_tls_name_backoff (
				name varchar(253) NOT NULL,
				ca varchar(32) NOT NULL,
				failure_count integer NOT NULL,
				next_order_time timestamp NOT NULL,

				PRIMARY KEY (name, ca)
			)
		`),
		// the purge, by the time each backoff held orders until
		newSqlMigration(`
			CREATE INDEX network_tls_name_backoff_next_order_time ON network_tls_name_backoff (next_order_time)
		`),

		// §13.9's kill switch (tls-4): a host of the network, or * for all of
		// them, with its reason and until_time, NULL while its case holds it.
		// The row goes with its keys when the case lifts it or until_time
		// passes.
		newSqlMigration(`
			CREATE TABLE network_tls_suspension (
				network_id uuid NOT NULL,
				host varchar(253) NOT NULL,
				reason varchar(256) NOT NULL,
				until_time timestamp NULL,

				PRIMARY KEY (network_id, host)
			)
		`),
		// the sweep of kills whose until_time passed
		newSqlMigration(`
			CREATE INDEX network_tls_suspension_until_time ON network_tls_suspension (until_time) WHERE until_time IS NOT NULL
		`),

		// tlsedge's connection records (tls-3), in hourly partitions by
		// end_time, which the partition registry creates ahead and retires at
		// 24 h once any §21.9 hold has copied its network's rows
		// (model/tls_connection_model.go). A connection's record is written as
		// it ends, so a connection that lasted days still lands in a partition
		// that exists. host is the published host within the network, @ or a
		// label; visitor_hash is the 16-byte keyed hash of the visitor's /24 or
		// /48 under the day's key, never an address. The primary key makes a
		// batch's retry insert nothing twice, and serves the abuse join by
		// connection_id.
		newSqlMigration(`
			CREATE TABLE tls_connection_record (
				connection_id uuid NOT NULL,
				network_id uuid NOT NULL,
				host varchar(253) NOT NULL,
				start_time timestamp NOT NULL,
				end_time timestamp NOT NULL,
				byte_count bigint NOT NULL,
				visitor_hash bytea NOT NULL,

				PRIMARY KEY (connection_id, end_time)
			) PARTITION BY RANGE (end_time)
		`),
		// one network's rows: the roll-up, and a hold's copy
		newSqlMigration(`
			CREATE INDEX tls_connection_record_network_id ON tls_connection_record (network_id, end_time)
		`),
		// daily counts per network and host (tls-3), kept 13 months: each hour
		// is added in the transaction that retires it
		newSqlMigration(`
			CREATE TABLE tls_connection_day (
				network_id uuid NOT NULL,
				host varchar(253) NOT NULL,
				day date NOT NULL,
				connection_count bigint NOT NULL,
				byte_count bigint NOT NULL,

				PRIMARY KEY (network_id, host, day)
			)
		`),
		// the 13-month retention cursor
		newSqlMigration(`
			CREATE INDEX tls_connection_day_day ON tls_connection_day (day)
		`),

		// Team custom-domain certificates (TLS-M6-05; DESIGN-DETAILS 17.2.3;
		// cert-1): a custom row names one custom host and its domain, the ACME
		// order its lock's holder recorded, the lock sequence of the claim
		// that last took it, whether it is an ARI renewal outside the budgets,
		// whether the CA refused its replaces, and why it failed or went back
		// to custom_queued. Every other row keeps NULL and the defaults.
		newSqlMigration(`
			ALTER TABLE network_tls_cert ADD COLUMN custom_host varchar(253) NULL
		`),
		newSqlMigration(`
			ALTER TABLE network_tls_cert ADD COLUMN custom_domain varchar(253) NULL
		`),
		newSqlMigration(`
			ALTER TABLE network_tls_cert ADD COLUMN order_url varchar(1024) NULL
		`),
		newSqlMigration(`
			ALTER TABLE network_tls_cert ADD COLUMN claim_seq bigint NOT NULL DEFAULT 0
		`),
		newSqlMigration(`
			ALTER TABLE network_tls_cert ADD COLUMN exempt bool NOT NULL DEFAULT false
		`),
		newSqlMigration(`
			ALTER TABLE network_tls_cert ADD COLUMN no_replaces bool NOT NULL DEFAULT false
		`),
		newSqlMigration(`
			ALTER TABLE network_tls_cert ADD COLUMN custom_reason varchar(24) NULL
		`),
		// 17.2.3's exclusions, held by the database: one open row a device
		// and host, one row in flight an account, one live certificate a
		// device and host that nothing has succeeded
		newSqlMigration(`
			CREATE UNIQUE INDEX network_tls_cert_custom_open ON network_tls_cert (sidecar_id, custom_host) WHERE state IN ('custom_queued', 'custom_ordering')
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_tls_cert_custom_in_flight ON network_tls_cert (network_id, custom_domain) WHERE state = 'custom_ordering'
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_tls_cert_custom_live ON network_tls_cert (sidecar_id, custom_host) WHERE state = 'custom_issued' AND successor_cert_id IS NULL
		`),
		// an account's work list
		newSqlMigration(`
			CREATE INDEX network_tls_cert_custom_work ON network_tls_cert (network_id, custom_domain) WHERE state IN ('custom_queued', 'custom_ordering', 'custom_revoking')
		`),
		// a host's newest chain: the CAA checks' recheck (TLS-M6-04) and the
		// listen facts' certified names
		newSqlMigration(`
			CREATE INDEX network_tls_cert_custom_host ON network_tls_cert (custom_host, not_before) WHERE custom_host IS NOT NULL
		`),
		// one customer ACME account a verified domain (17.2.3): its URI and
		// CA, the key's sequence and RFC 7638 thumbprint, public values, the
		// secret repo holding the key file and, while a key change is in
		// flight, the next key's; the lock's sequence, holder, row, purpose
		// and lease; the CA's 429 holds; and each ordering desktop's last
		// poll, kept 7 days. The lock's and the holds' times are the
		// database's clock. Never the account key.
		newSqlMigration(`
			CREATE TABLE network_tls_account (
				network_id uuid NOT NULL,
				domain varchar(253) NOT NULL,
				ca varchar(16) NOT NULL,
				account_uri varchar(1024) NOT NULL,
				key_seq bigint NOT NULL,
				key_thumbprint bytea NOT NULL,
				key_repo_id uuid NOT NULL,
				next_key_thumbprint bytea NULL,
				next_key_repo_id uuid NULL,
				lock_seq bigint NOT NULL DEFAULT 0,
				lock_sidecar_id uuid NULL,
				lock_cert_id uuid NULL,
				lock_purpose varchar(8) NULL,
				lock_until timestamp NULL,
				hold_new_until timestamp NULL,
				hold_all_until timestamp NULL,
				orderer_seen jsonb NOT NULL DEFAULT '{}',
				create_time timestamp NOT NULL,

				PRIMARY KEY (network_id, domain)
			)
		`),
		// what 17.2.8's budgets replay: one row each certificate, new order,
		// failed authorization or failed route probe, kept 16 days
		// (CertsCustomSettings.SpendRetention, QD-996)
		newSqlMigration(`
			CREATE TABLE network_tls_custom_spend (
				spend_id uuid NOT NULL,
				network_id uuid NOT NULL,
				domain varchar(253) NOT NULL,
				custom_host varchar(253) NOT NULL,
				registered_domain varchar(253) NOT NULL,
				ca varchar(16) NOT NULL,
				account_uri varchar(1024) NOT NULL,
				kind varchar(16) NOT NULL,
				cert_id uuid NULL,
				at timestamp NOT NULL,

				PRIMARY KEY (spend_id)
			)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_tls_custom_spend_certificate ON network_tls_custom_spend (cert_id) WHERE kind = 'certificate'
		`),
		newSqlMigration(`
			CREATE INDEX network_tls_custom_spend_host ON network_tls_custom_spend (ca, custom_host, kind, at)
		`),
		newSqlMigration(`
			CREATE INDEX network_tls_custom_spend_registered_domain ON network_tls_custom_spend (ca, registered_domain, kind, at)
		`),
		newSqlMigration(`
			CREATE INDEX network_tls_custom_spend_account ON network_tls_custom_spend (account_uri, kind, at)
		`),
		// the retention's purge
		newSqlMigration(`
			CREATE INDEX network_tls_custom_spend_at ON network_tls_custom_spend (at)
		`),
		// a network's deletion
		newSqlMigration(`
			CREATE INDEX network_tls_custom_spend_network_id ON network_tls_custom_spend (network_id, spend_id)
		`),
		// a delegated DNS-01 challenge's receipt (QD-1165), one a domain and claim: the certificate row, the claim's
		// sequence, holder and digest that api captured, the acme name and root it is written at, and the certs
		// worker's write: its state, its dispatches with the time of the last and the root's serial then, the serial
		// it took or why none was made, and the newest answer of /dns/ready for that serial with when it was read and
		// asked for. Its times are the database's clock, and it goes at expire_time, the challenge's own hour from
		// its capture (model.TlsCustomChallengeSettings.ReceiptLifetime). State, refusal and answer are varchar,
		// never ENUM.
		newSqlMigration(`
			CREATE TABLE network_tls_custom_challenge (
				challenge_id uuid NOT NULL,
				network_id uuid NOT NULL,
				domain varchar(253) NOT NULL,
				claim_seq bigint NOT NULL,
				cert_id uuid NOT NULL,
				sidecar_id uuid NOT NULL,
				root varchar(256) NOT NULL,
				name varchar(256) NOT NULL,
				value varchar(64) NOT NULL,
				state varchar(16) NOT NULL,
				capture_time timestamp NOT NULL,
				expire_time timestamp NOT NULL,
				dispatch_count integer NOT NULL DEFAULT 0,
				dispatch_time timestamp NULL,
				floor_serial bigint NULL,
				serial bigint NULL,
				write_time timestamp NULL,
				refusal varchar(16) NULL,
				retry_time timestamp NULL,
				ready_answer varchar(16) NULL,
				ready_time timestamp NULL,
				ready_request_time timestamp NULL,

				PRIMARY KEY (challenge_id)
			)
		`),
		// one receipt a domain and claim
		newSqlMigration(`
			CREATE UNIQUE INDEX network_tls_custom_challenge_claim ON network_tls_custom_challenge (network_id, domain, claim_seq)
		`),
		// GET /tls/custom-challenge/<serial>
		newSqlMigration(`
			CREATE INDEX network_tls_custom_challenge_serial ON network_tls_custom_challenge (network_id, serial) WHERE serial IS NOT NULL
		`),
		// the retention's purge
		newSqlMigration(`
			CREATE INDEX network_tls_custom_challenge_expire_time ON network_tls_custom_challenge (expire_time)
		`),

		// §13.7's remembered sign-ins at the TLS edge (tls-5; owner decision 811; tls-signin-plan-remembered-sign-ins,
		// QD-1507): one row a visitor's user and published origin, with the network the sign-in named, the client
		// that signed in (NULL where the sign-in held none, tls-signin-plan-client-claim), the first and the last
		// sign-in, and whether the last consented to accept_charge. A redemption upserts it, and it goes 90 days
		// past its last sign-in (model.TlsSignInSettings.Retention). origin is the endpoint's as its client_id writes
		// it, which names a published host, never a visitor's address (I-13).
		newSqlMigration(`
			CREATE TABLE network_tls_sign_in (
				user_id uuid NOT NULL,
				network_id uuid NOT NULL,
				origin varchar(1024) NOT NULL,
				ur_client_id uuid NULL,
				first_time timestamp NOT NULL,
				last_time timestamp NOT NULL,
				accept_charge bool NOT NULL DEFAULT false,

				PRIMARY KEY (user_id, origin)
			)
		`),
		// the retention's purge
		newSqlMigration(`
			CREATE INDEX network_tls_sign_in_last_time ON network_tls_sign_in (last_time)
		`),
		// an edge login's code names the client that signed in until its redemption (api-11), NULL where the
		// sign-in held none and for every other code. Catalog-only, but each authorization queues behind ADD
		// COLUMN's lock, so its wait is bounded as MG0's are.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE oauth_authorization_code ADD COLUMN ur_client_id uuid NULL
		`),

		// §13.7's charge grants (tls-5; owner decisions 812, 813): one row a grant, the visitor's consent to pay for
		// its own data at one endpoint. It names the visitor's user, the network that pays and the client that
		// signed in (NULL for none), the endpoint's network, host as the SNI names it and port, the endpoint's
		// visitor_pays at the last sign-in, ask or required, and the grant's issue, its last renewal, expiry and
		// revocation. month_byte_count is the bytes the grant paid for in the month month_start begins, which
		// tls_connection_record's roll-up adds (tls-signin-plan-month-bytes, QD-1505). No column holds the visitor's
		// address: the /64 or /32 rides only the signed grant (I-13). A redemption writes the row, and it goes 30
		// days past its expiry or revocation (model.TlsChargeGrantSettings.Retention).
		newSqlMigration(`
			CREATE TABLE network_tls_charge_grant (
				grant_id uuid NOT NULL,
				visitor_user_id uuid NOT NULL,
				visitor_network_id uuid NOT NULL,
				visitor_client_id uuid NULL,
				endpoint_network_id uuid NOT NULL,
				host varchar(253) NOT NULL,
				port int NOT NULL,
				visitor_pays varchar(16) NOT NULL,
				issue_time timestamp NOT NULL,
				renew_time timestamp NOT NULL,
				expire_time timestamp NOT NULL,
				revoke_time timestamp NULL,
				month_start date NULL,
				month_byte_count bigint NOT NULL DEFAULT 0,

				PRIMARY KEY (grant_id)
			)
		`),
		// a visitor's grants: GET /oauth/charge-grants and the revoke
		newSqlMigration(`
			CREATE INDEX network_tls_charge_grant_visitor ON network_tls_charge_grant (visitor_user_id, visitor_network_id)
		`),
		// the retention's purge
		newSqlMigration(`
			CREATE INDEX network_tls_charge_grant_expire_time ON network_tls_charge_grant (expire_time)
		`),
		// A visitor's active grant at this endpoint, serialized by the visitor's site lock.
		newSqlMigration(`
			CREATE INDEX network_tls_charge_grant_standing ON network_tls_charge_grant (visitor_user_id, visitor_network_id, endpoint_network_id, host, port, expire_time) WHERE revoke_time IS NULL
		`),
		// the revoked grants whose {tcr_} marks stand, which the marks are rebuilt from
		newSqlMigration(`
			CREATE INDEX network_tls_charge_grant_revoked ON network_tls_charge_grant (expire_time, grant_id) WHERE revoke_time IS NOT NULL
		`),
		// an accept-charge code's signed grant until its redemption, sealed under a key derived from the code itself,
		// which api keeps only hashed (api-11, I-13); NULL for every other code. Catalog-only, its lock wait bounded as
		// ur_client_id's is.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE oauth_authorization_code ADD COLUMN charge_grant_seal bytea NULL
		`),
		// a connection a charge grant bound (tls-3; owner decisions 812, 813): the grant, the visitor's network that
		// paid, and the bytes it paid for, from the bind on, both ways. NULL and 0 for every other connection.
		newSqlMigration(`
			ALTER TABLE tls_connection_record ADD COLUMN grant_id uuid NULL
		`),
		newSqlMigration(`
			ALTER TABLE tls_connection_record ADD COLUMN payer_network_id uuid NULL
		`),
		newSqlMigration(`
			ALTER TABLE tls_connection_record ADD COLUMN bound_byte_count bigint NOT NULL DEFAULT 0
		`),
		// a grant's hours not yet retired: GET /oauth/charge-grants' bytes this month
		newSqlMigration(`
			CREATE INDEX tls_connection_record_grant_id ON tls_connection_record (grant_id, end_time) WHERE grant_id IS NOT NULL
		`),
	}
}

// MG5's §14 part: smtp_complaint and smtp_dmarc_daily, §14.14's report tables
// (SMTP-M5-06), which plan-SMTP-report-intake-home moved here from MG9 so
// mxedge's platform block counts reports from M5; the rest of smtp_* stays in
// MG9. Every column is one of §2.8 smtp-5's: a report's reporter, type and
// arrival, its attribution fields and join result, its sealed copy, and an
// aggregate's counts per network, day, reporter, header_from and report id, for
// URnetwork's sending addresses only. No column holds a recipient, a reporter's
// address, the last-hop Received IP or any other third-party address, a body or
// report text (D-SMTP-10, I-13). Types, results and kinds are varchar, never
// ENUM. Nothing reads these tables unless the binary links MG5
// (server.SidecarMg5Linked).
func sidecarMg5SmtpMigrations() []any {
	return []any{
		// an attributed report (smtp-5), or an aggregate's sealed copy under type
		// rua or tlsrpt, which counts as no complaint (plan-SMTP-small-readings
		// #14). reporter is the verified DKIM d= of the operator that sent it,
		// NULL for role mail, whose sender is never kept. message_id_hash is
		// SHA-256 of the reported Message-ID. sealed_report is the raw report
		// under the network mail key, NULL when no key was held and cleared at
		// 30 days (owner decision 78); the row stays 13 months.
		newSqlMigration(`
			CREATE TABLE smtp_complaint (
				complaint_id uuid NOT NULL,
				network_id uuid NOT NULL,
				reporter varchar(253) NULL,
				complaint_type varchar(32) NOT NULL,
				arrival_time timestamp NOT NULL,
				domain varchar(253) NULL,
				dkim_domain varchar(253) NULL,
				dkim_selector varchar(63) NULL,
				dkim_result varchar(32) NULL,
				message_id_hash bytea NULL,
				x_ur_ref varchar(64) NULL,
				feedback_id varchar(128) NULL,
				join_result varchar(32) NULL,
				sealed_report bytea NULL,

				PRIMARY KEY (complaint_id)
			)
		`),
		// one network's reports by arrival: GET /smtp/reports?since=, and
		// §14.8's rates and halts
		newSqlMigration(`
			CREATE INDEX smtp_complaint_network_id ON smtp_complaint (network_id, arrival_time)
		`),
		// §14.8's each (network, Message-ID hash) counting once
		newSqlMigration(`
			CREATE INDEX smtp_complaint_message_id_hash ON smtp_complaint (network_id, message_id_hash) WHERE message_id_hash IS NOT NULL
		`),
		// the 13-month retention cursor
		newSqlMigration(`
			CREATE INDEX smtp_complaint_arrival_time ON smtp_complaint (arrival_time)
		`),
		// the 30-day clearing of sealed copies, whose rows leave this index as
		// they clear
		newSqlMigration(`
			CREATE INDEX smtp_complaint_sealed_arrival_time ON smtp_complaint (arrival_time) WHERE sealed_report IS NOT NULL
		`),

		// an aggregate's counts (smtp-5), DMARC RUA or TLS-RPT by kind, one row
		// per network, day, reporter, header_from (a TLS-RPT policy domain) and
		// report id, and for TLS-RPT per policy type, '' for DMARC. day is the UTC
		// day the report covers. Only rows from URnetwork's sending addresses
		// reach here, so no third-party address does. A report counts once per
		// (reporter, report_id) whatever networks its rows name (D-SMTP-23),
		// which the store holds under a transaction-scoped lock on the pair;
		// kept 13 months.
		newSqlMigration(`
			CREATE TABLE smtp_dmarc_daily (
				network_id uuid NOT NULL,
				day date NOT NULL,
				reporter varchar(253) NOT NULL,
				header_from varchar(253) NOT NULL,
				report_id varchar(1024) NOT NULL,
				policy_type varchar(16) NOT NULL,
				kind varchar(16) NOT NULL,
				arrival_time timestamp NOT NULL,
				message_count bigint NOT NULL,
				dkim_pass_count bigint NOT NULL,
				spf_pass_count bigint NOT NULL,
				quarantine_count bigint NOT NULL,
				reject_count bigint NOT NULL,
				success_count bigint NOT NULL,
				failure_count bigint NOT NULL,

				PRIMARY KEY (network_id, day, reporter, header_from, report_id, policy_type)
			)
		`),
		// a report's rows, whose existence answers InsertAggregate's once
		newSqlMigration(`
			CREATE INDEX smtp_dmarc_daily_report ON smtp_dmarc_daily (reporter, report_id)
		`),
		// the 13-month retention cursor, and the RUA check's pages of one day's
		// networks in id order (SMTP-M9-17)
		newSqlMigration(`
			CREATE INDEX smtp_dmarc_daily_day ON smtp_dmarc_daily (day, network_id)
		`),
	}
}

// MG5's §16 part: approval_use, §12.8's DNS gate (MCP-M3-23), built dark at M3
// and registered with MG5 at M5's Gn-out (plan-MCP-fs25-gate-before-dns). Every
// column is one of §2.8 api-10's: per use of a server-gated approval, its index,
// the effect key the request named (its Idempotency-Key, a hash), its state,
// done or cancelled, the effect's result, its time, and the decision's expiry
// the gate checked, the earliest under k approvers (QD-100). A cancelled row has
// no effect key (QD-503), and UNIQUE treats NULLs as distinct, so many fit.
// state is varchar, never ENUM. Nothing reads it unless the binary links MG5
// (server.SidecarMg5Linked).
func sidecarMg5ApprovalMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE approval_use (
				network_id uuid NOT NULL,
				approval_id uuid NOT NULL,
				use_index integer NOT NULL,
				effect_key bytea NULL,
				state varchar(16) NOT NULL,
				result bytea NULL,
				create_time timestamp NOT NULL,
				not_after timestamp NOT NULL,

				PRIMARY KEY (approval_id, use_index),
				UNIQUE (approval_id, effect_key),
				CHECK (state = 'cancelled' OR effect_key IS NOT NULL)
			)
		`),
		// the hourly sweep's cursor: rows a day past their decision's not_after
		newSqlMigration(`
			CREATE INDEX approval_use_not_after ON approval_use (not_after)
		`),
	}
}

// MG5's §21 part: the seven abuse tables (ABUSE-M5-03), all of §2.8 api-14 and
// exactly the seven §21.16 names. Kinds, states and classes are varchar, never
// ENUM, so a new value is a code change and no migration. No column holds a
// client address, a URL path, report text or a reporter's address (I-13), and a
// reviewer, signer or user is an opaque id. Indexes serve lookups by case id
// and join key, one network's own rows, review clocks and retention cursors;
// none serves a read across networks. Nothing reads these tables unless the
// binary links MG5 (server.SidecarMg5Linked).
func sidecarMg5AbuseMigrations() []any {
	return []any{
		// §21.8's cases: one per report target, a later report on the same
		// network, target and category coalescing into the open one. network_id
		// is NULL until a join names a network. barred marks a sealing order or
		// a CSAM case, which tells the network nothing (§21.8). Kept 13 months
		// after the case last closes (plan-ABUSE-small-readings #9).
		newSqlMigration(`
			CREATE TABLE abuse_case (
				case_id uuid NOT NULL,
				network_id uuid NULL,
				category varchar(32) NOT NULL,
				target_kind varchar(16) NOT NULL,
				target varchar(256) NOT NULL,
				reporter_class varchar(32) NOT NULL,
				join_kind varchar(16) NOT NULL,
				join_key varchar(256) NOT NULL,
				state varchar(16) NOT NULL,
				barred bool NOT NULL DEFAULT false,
				review_due_time timestamp NULL,
				create_time timestamp NOT NULL,
				close_time timestamp NULL,

				PRIMARY KEY (case_id)
			)
		`),
		// the abuse role's join-key lookup (§21.10)
		newSqlMigration(`
			CREATE INDEX abuse_case_join ON abuse_case (join_kind, join_key, case_id)
		`),
		// one network's open cases: coalescing a report, and DNS-M5-15's
		// open-case check
		newSqlMigration(`
			CREATE INDEX abuse_case_network_open ON abuse_case (network_id, target, category) WHERE state = 'open'
		`),
		// §21.8's review clocks
		newSqlMigration(`
			CREATE INDEX abuse_case_review_due_time ON abuse_case (review_due_time, case_id) WHERE state = 'open'
		`),
		// the 13-month retention cursor
		newSqlMigration(`
			CREATE INDEX abuse_case_close_time ON abuse_case (close_time, case_id) WHERE close_time IS NOT NULL
		`),

		// §21.4's actions and lifts, each under its caller's action_id, which a
		// restore re-applies idempotently (§21.10). A lift is its own row, kind
		// lift, target the lifted action's id (plan-ABUSE-small-readings #11).
		// network_id is NULL for a platform-wide breaker level
		// (plan-ABUSE-metadata-rows #5). applied_time and mailed_time mark the
		// effect and the off-site record after commit.
		newSqlMigration(`
			CREATE TABLE abuse_action (
				action_id uuid NOT NULL,
				case_id uuid NOT NULL,
				network_id uuid NULL,
				category varchar(32) NOT NULL,
				kind varchar(32) NOT NULL,
				target varchar(256) NOT NULL,
				until_time timestamp NULL,
				by_machine bool NOT NULL,
				review_state varchar(16) NOT NULL,
				reviewer_id uuid NULL,
				review_reason varchar(2048) NULL,
				review_time timestamp NULL,
				applied_time timestamp NULL,
				mailed_time timestamp NULL,
				create_time timestamp NOT NULL,

				PRIMARY KEY (action_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX abuse_action_case_id ON abuse_action (case_id, action_id)
		`),
		// one network's history, which §21.4's ladders and §21.7's standing read
		newSqlMigration(`
			CREATE INDEX abuse_action_network_id ON abuse_action (network_id, create_time) WHERE network_id IS NOT NULL
		`),
		// the action pass's cursor over rows whose effect or record is owed
		newSqlMigration(`
			CREATE INDEX abuse_action_owed ON abuse_action (create_time, action_id) WHERE applied_time IS NULL OR mailed_time IS NULL
		`),

		// §21.8's appeals: an Owner or Admin files, a second reviewer decides
		// with reasons. Of free text only the appeal's own reason is kept.
		newSqlMigration(`
			CREATE TABLE abuse_appeal (
				appeal_id uuid NOT NULL,
				case_id uuid NOT NULL,
				network_id uuid NOT NULL,
				user_id uuid NOT NULL,
				reason varchar(2048) NOT NULL,
				state varchar(16) NOT NULL,
				reviewer_id uuid NULL,
				decision_reason varchar(2048) NULL,
				create_time timestamp NOT NULL,
				decide_time timestamp NULL,

				PRIMARY KEY (appeal_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX abuse_appeal_case_id ON abuse_appeal (case_id, appeal_id)
		`),
		// the appeals waiting for a reviewer
		newSqlMigration(`
			CREATE INDEX abuse_appeal_pending ON abuse_appeal (create_time, appeal_id) WHERE decide_time IS NULL
		`),

		// §21.7's standing, a row only while restricted or suspended
		// (plan-ABUSE-small-readings #3), gone once no longer current.
		newSqlMigration(`
			CREATE TABLE network_abuse_state (
				network_id uuid NOT NULL,
				state varchar(16) NOT NULL,
				case_id uuid NOT NULL,
				until_time timestamp NULL,
				update_time timestamp NOT NULL,

				PRIMARY KEY (network_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_abuse_state_until_time ON network_abuse_state (until_time) WHERE until_time IS NOT NULL
		`),

		// §21.9's holds, mirrored to hold/ (plan-ABUSE-hold-format). Part 0 is
		// the hold itself; parts 1 and up each hold at most 16 MiB of compressed
		// copied rows (plan-ABUSE-metadata-rows #3), with the hold's own columns
		// NULL. scope is the hold object's scope value, "network" or a list of
		// repo ids. renew_time set refuses a second renewal, and report_2258a's
		// year runs from report_time.
		newSqlMigration(`
			CREATE TABLE abuse_legal_hold (
				network_id uuid NOT NULL,
				case_id uuid NOT NULL,
				part integer NOT NULL,
				kind varchar(16) NULL,
				scope jsonb NULL,
				place_time timestamp NULL,
				report_time timestamp NULL,
				renew_time timestamp NULL,
				expire_time timestamp NULL,
				copied_rows bytea NULL,
				copy_state varchar(16) NULL,

				PRIMARY KEY (network_id, case_id, part)
			)
		`),
		// the deadline cursor
		newSqlMigration(`
			CREATE INDEX abuse_legal_hold_expire_time ON abuse_legal_hold (expire_time) WHERE part = 0
		`),

		// §21.10: every abuse-role read, by case id or join key, the key itself
		// never kept. Kept 3 years.
		newSqlMigration(`
			CREATE TABLE abuse_access_log (
				log_id uuid NOT NULL,
				reviewer_id uuid NOT NULL,
				lookup_kind varchar(16) NOT NULL,
				case_id uuid NULL,
				access_time timestamp NOT NULL,

				PRIMARY KEY (log_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX abuse_access_log_access_time ON abuse_access_log (access_time, log_id)
		`),

		// §21.9's legal requests and productions, each production signed off
		// by one legal and one engineering id (§21.10). Kept 3 years.
		newSqlMigration(`
			CREATE TABLE legal_request (
				request_id uuid NOT NULL,
				case_id uuid NOT NULL,
				instrument varchar(32) NOT NULL,
				country varchar(2) NOT NULL,
				network_ids uuid[] NOT NULL DEFAULT '{}',
				sealed bool NOT NULL DEFAULT false,
				seal_until timestamp NULL,
				due_time timestamp NULL,
				production_state varchar(16) NOT NULL,
				legal_signoff_id uuid NULL,
				engineering_signoff_id uuid NULL,
				create_time timestamp NOT NULL,
				close_time timestamp NULL,

				PRIMARY KEY (request_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX legal_request_case_id ON legal_request (case_id, request_id)
		`),
		// the production clocks
		newSqlMigration(`
			CREATE INDEX legal_request_due_time ON legal_request (due_time, request_id) WHERE close_time IS NULL
		`),
		// the 3-year retention cursor
		newSqlMigration(`
			CREATE INDEX legal_request_close_time ON legal_request (close_time, request_id) WHERE close_time IS NOT NULL
		`),
	}
}

// MG6 (§19.7): what M6 first reads ungated.
func sidecarMg6Migrations() []any {
	return slices.Concat(
		sidecarMg6TeamMigrations(),
		sidecarMg6AclMigrations(),
		sidecarMg6DnsMigrations(),
		sidecarMg6BridgeMigrations(),
		sidecarMg6QuotaMigrations(),
		sidecarMg6DirectoryGroupMigrations(),
		sidecarMg6IdpKeyMigrations(),
		sidecarMg6ClientListMigrations(),
		sidecarMg6ShareStatementMigrations(),
		[]any{
			// the group's marker (SidecarMg6Linked); it changes nothing
			newCodeMigration(sidecarMg6MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG6's §7 part: the Team tables (TEAM-M6-01 creates all nine, the later TEAM
// tasks read and write them). Every column is one §2.8's rows name: api-2's
// team settings and SCIM bearer's SHA-256, api-3's members, invitations, IdP
// configuration, verified domains and SCIM changes, api-1's IdP identities,
// api-11's OAuth clients and api-8's webhooks. Groups, tags, device names and
// admissions are never here:
// they live in the config repo (owner decision 46). Roles are §7.5's seven as
// lowercase words, mirrored from the config repo (TEAM-M6-03). Nothing reads or
// writes these tables unless the binary links MG6 (server.SidecarMg6Linked), and
// each goes with its network.
func sidecarMg6TeamMigrations() []any {
	return []any{
		// §7.5's team: a network POST /network/team-create made, kept for the
		// network's life. Its admin_user_id is a synthetic owner-of-record that
		// never signs in (D-TEAM-2); sso_required is §7.6's sign-in rule, which
		// refuses every sign-in but the team's IdP; scim_token_sha256 is the
		// SHA-256 of §7.6's SCIM bearer while SCIM is on, never the bearer,
		// which POST /network/scim-token sets and clears (QD-828; §2.8 api-2)
		newSqlMigration(`
			CREATE TABLE network_team (
				network_id uuid NOT NULL,
				sso_required bool NOT NULL DEFAULT false,
				scim_token_sha256 bytea NULL,

				PRIMARY KEY (network_id)
			)
		`),

		// §7.5's members: member_id is new per join and rides in tokens and
		// rev/ objects, so a re-invite never revives an old token. One live
		// membership per user and network; a removal deletes the row. pending
		// is §7.6's JIT state, and reauth_deadline bounds access after an IdP
		// disables the user where no SCIM runs. rights holds the management
		// rights the team's own roles give the member, as sidecar.MemberRights'
		// bits, mirrored from the config repo as the role is
		newSqlMigration(`
			CREATE TABLE network_member (
				member_id uuid NOT NULL,
				network_id uuid NOT NULL,
				user_id uuid NOT NULL,
				email varchar(256) NULL,
				role varchar(32) NOT NULL,
				rights integer NOT NULL DEFAULT 0,
				pending bool NOT NULL DEFAULT false,
				reauth_deadline timestamp NULL,

				PRIMARY KEY (member_id)
			)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_member_network_id_user_id ON network_member (network_id, user_id)
		`),
		// a user's networks (POST /auth/network-switch, a user's deletion)
		newSqlMigration(`
			CREATE INDEX network_member_user_id ON network_member (user_id, network_id)
		`),

		// §7.5's invitations: only the token's SHA-256 is stored, never the token
		// or the link's fragment. A row goes when its invite ends, at most 30 days
		// on; one that was accepted loses its email then
		newSqlMigration(`
			CREATE TABLE network_invite (
				invite_id uuid NOT NULL,
				network_id uuid NOT NULL,
				token_sha256 bytea NOT NULL,
				email varchar(256) NOT NULL,
				role varchar(32) NOT NULL,
				expire_time timestamp NOT NULL,

				PRIMARY KEY (invite_id),
				UNIQUE (token_sha256)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_invite_network_id ON network_invite (network_id, invite_id)
		`),
		newSqlMigration(`
			CREATE INDEX network_invite_expire_time ON network_invite (expire_time, invite_id)
		`),

		// §7.6's OIDC IdPs: issuer, client, and how the client authenticates,
		// private_key_jwt or a secret encrypted under a vault key, never in the
		// clear
		newSqlMigration(`
			CREATE TABLE network_idp (
				idp_id uuid NOT NULL,
				network_id uuid NOT NULL,
				issuer varchar(1024) NOT NULL,
				client_id varchar(1024) NOT NULL,
				client_auth varchar(32) NOT NULL,
				client_secret_ciphertext bytea NULL,

				PRIMARY KEY (idp_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_idp_network_id ON network_idp (network_id, idp_id)
		`),

		// §7.6's identity is (idp_id, sub), never an email (D-TEAM-4)
		newSqlMigration(`
			CREATE TABLE network_idp_identity (
				idp_id uuid NOT NULL,
				sub varchar(255) NOT NULL,
				user_id uuid NOT NULL,

				PRIMARY KEY (idp_id, sub)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_idp_identity_user_id ON network_idp_identity (user_id, idp_id)
		`),

		// §7.6's domains: the TXT _urnetwork-challenge.<domain> value a network
		// proves, checked daily and dropped after 7 failed days (fail_time starts
		// the failing run). One network per verified domain
		newSqlMigration(`
			CREATE TABLE network_domain (
				network_id uuid NOT NULL,
				domain varchar(253) NOT NULL,
				challenge varchar(64) NOT NULL,
				verify_time timestamp NULL,
				check_time timestamp NULL,
				fail_time timestamp NULL,

				PRIMARY KEY (network_id, domain)
			)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_domain_verified_domain ON network_domain (domain) WHERE verify_time IS NOT NULL
		`),

		// §7.8's OAuth clients: ur-oauth-<id> with its secret's SHA-256, never
		// the secret, until revoked. A client's scopes are cut to its creating
		// member's role (§7.5), so the creator is a member_id, which a re-join
		// never reuses
		newSqlMigration(`
			CREATE TABLE network_oauth_client (
				oauth_client_id uuid NOT NULL,
				network_id uuid NOT NULL,
				secret_sha256 bytea NOT NULL,
				scopes jsonb NOT NULL,
				creator_member_id uuid NOT NULL,

				PRIMARY KEY (oauth_client_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_oauth_client_network_id ON network_oauth_client (network_id, oauth_client_id)
		`),

		// §7.6's SCIM changes awaiting an admin device, kept at most 7 days from
		// create_time; detail is the change as the server normalized it
		newSqlMigration(`
			CREATE TABLE network_scim_change (
				change_id uuid NOT NULL,
				network_id uuid NOT NULL,
				member_id uuid NULL,
				kind varchar(32) NOT NULL,
				detail jsonb NULL,
				create_time timestamp NOT NULL,

				PRIMARY KEY (change_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_scim_change_network_id ON network_scim_change (network_id, change_id)
		`),
		newSqlMigration(`
			CREATE INDEX network_scim_change_create_time ON network_scim_change (create_time, change_id)
		`),

		// §7.11's SIEM webhooks: the endpoint and its delivery state, the admin
		// event seq delivered through, the next try and the start of a failing
		// run, which retries for 24 hours
		newSqlMigration(`
			CREATE TABLE network_audit_webhook (
				webhook_id uuid NOT NULL,
				network_id uuid NOT NULL,
				url varchar(2048) NOT NULL,
				delivered_seq bigint NOT NULL DEFAULT 0,
				next_time timestamp NULL,
				fail_time timestamp NULL,

				PRIMARY KEY (webhook_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_audit_webhook_network_id ON network_audit_webhook (network_id, webhook_id)
		`),
		newSqlMigration(`
			CREATE INDEX network_audit_webhook_next_time ON network_audit_webhook (next_time, webhook_id) WHERE next_time IS NOT NULL
		`),

		// §7.5's joins: the proof an invited person's first device sends the
		// device that invited them, one row a device, which the server cannot
		// check. A row goes when the device is admitted, refused or removed,
		// with its member or its network, and at most 30 days on
		newSqlMigration(`
			CREATE TABLE network_invite_join (
				sidecar_id uuid NOT NULL,
				network_id uuid NOT NULL,
				member_id uuid NOT NULL,
				invite_id uuid NOT NULL,
				mac bytea NOT NULL CHECK (octet_length(mac) = 32),
				create_time timestamp NOT NULL,

				PRIMARY KEY (sidecar_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_invite_join_network_id ON network_invite_join (network_id, sidecar_id)
		`),
		newSqlMigration(`
			CREATE INDEX network_invite_join_create_time ON network_invite_join (create_time, sidecar_id)
		`),

		// an invite's maker, whose own devices read its joins, and what its
		// acceptance gave: the person, the membership and the keys, so the same
		// person can ask again after a lost answer
		newSqlMigration(`
			ALTER TABLE network_invite
				ADD COLUMN inviter_member_id uuid NULL,
				ADD COLUMN accept_user_id uuid NULL,
				ADD COLUMN accept_member_id uuid NULL,
				ADD COLUMN accept_time timestamp NULL,
				ADD COLUMN accept_key_count integer NOT NULL DEFAULT 0
		`),
	}
}

// MG6's §8 part: network_acl_share (ACL-M6-03), §8.11's invites. Every column
// is one of §2.8 api-9's: the SHA-256 of the invite's 256-bit code, never the
// code, the inviting network, the share its invite filed (network_bridge_share,
// whose rows hold the accepting networks), the uses left and the 7-day window.
// A row goes once its window closes or its share is ended, and with its network;
// at no use left it answers only the networks that hold a share of it. No dump
// holds it (§19.6). Nothing reads it unless the binary links MG6
// (server.SidecarMg6Linked).
func sidecarMg6AclMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE network_acl_share (
				code_hash bytea NOT NULL,
				network_id uuid NOT NULL,
				share_id uuid NOT NULL,
				use_count integer NOT NULL CHECK (0 <= use_count),
				create_time timestamp NOT NULL,
				expire_time timestamp NOT NULL,

				PRIMARY KEY (code_hash)
			)
		`),
		// a network's deletion
		newSqlMigration(`
			CREATE INDEX network_acl_share_network_id ON network_acl_share (network_id, code_hash)
		`),
		// the sweep of closed windows
		newSqlMigration(`
			CREATE INDEX network_acl_share_expire_time ON network_acl_share (expire_time, code_hash)
		`),
	}
}

// MG6's §12 part: the columns M6's aliases and custom domains first read
// ungated, each nullable on a table an earlier part creates. dns_label's
// certified_time is §2.8 api-2's (plan-DNS-metadata-rows #3): set by certs
// when a chain naming an alias issues, after which the alias answers its
// label's records (DNS-M6-01, reading 11); a label row never has one.
// network_domain's acme_token is api-3's (QD-175, plan-DNS-metadata-rows #1):
// 16 random bytes in lowercase base32 with no padding, minted when the domain
// first verifies and fixed for the row's life, the name certs writes a
// delegated DNS-01 value at, <acme_token>.acme.<root> (DNS-M6-02).
// network_dns_zone's report_token is dns-1's (plan-DNS-rua-token,
// plan-DNS-metadata-rows #8): 16 random bytes in lowercase base32 with no
// padding, minted with the zone's system set and fixed for the network's life,
// public in _dmarc's and _smtp._tls's rua (DNS-M8-01), and the key mxedge's
// report listener maps a report to its network by. Nothing reads any of these
// columns unless the binary links MG6 (server.SidecarMg6Linked). acme_token's
// unique index is built in the transaction, since this group's §7 part creates
// network_domain; report_token's is built online, since MG5 creates
// network_dns_zone and it holds rows by the time this group applies (§19.7).
func sidecarMg6DnsMigrations() []any {
	return []any{
		newSqlMigration(`
			ALTER TABLE dns_label ADD COLUMN certified_time timestamp NULL
		`),
		newSqlMigration(`
			ALTER TABLE network_domain ADD COLUMN acme_token varchar(26) NULL
		`),
		// a token names one domain, which certs' challenge route resolves
		newSqlMigration(`
			CREATE UNIQUE INDEX network_domain_acme_token ON network_domain (acme_token) WHERE acme_token IS NOT NULL
		`),
		newSqlMigration(`
			ALTER TABLE network_dns_zone ADD COLUMN report_token varchar(26) NULL
		`),
		// a token names one zone, which a report's rua resolves. Built
		// concurrently, so the zones' writers keep writing through the scan,
		// and so outside a transaction, where a concurrent build cannot run.
		// The restart step drops only what an interrupted build of this index
		// left, an invalid index that writes may still maintain. No token
		// exists yet to collide: only a binary that links MG6 mints one, and it
		// is unready until the database reaches MG6's marker, after this entry.
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS network_dns_zone_report_token`,
			`CREATE UNIQUE INDEX CONCURRENTLY network_dns_zone_report_token ON network_dns_zone (report_token) WHERE report_token IS NOT NULL`,
			`CREATE UNIQUE INDEX network_dns_zone_report_token ON network_dns_zone (report_token) WHERE report_token IS NOT NULL`,
		),
	}
}

// MG6's §17 part: network_bridge_share (BRIDGE's tasks). Every column is one of
// §2.8 api-9's: the share, the sharing network and the network it invited, its
// target and alias tables sealed under a key the invite code derives and the
// server cannot (§17.9, I-2), their versions, and the accept status, varchar
// and never ENUM. No prefix, address or key is in the clear. A row is kept until
// the share is revoked, and goes with either network. Nothing reads it unless
// the binary links MG6 (server.SidecarMg6Linked).
func sidecarMg6BridgeMigrations() []any {
	return []any{
		// network_id shares its targets; invited_network_id, the accepting
		// network, is bound at accept with its alias table and status, and
		// stays NULL until then
		newSqlMigration(`
			CREATE TABLE network_bridge_share (
				share_id uuid NOT NULL,
				network_id uuid NOT NULL,
				invited_network_id uuid NULL,
				target_table bytea NOT NULL,
				target_table_version bigint NOT NULL,
				alias_table bytea NULL,
				alias_table_version bigint NOT NULL DEFAULT 0,
				accept_status varchar(32) NULL,

				PRIMARY KEY (share_id)
			)
		`),
		// a network's deletion, either side
		newSqlMigration(`
			CREATE INDEX network_bridge_share_network_id ON network_bridge_share (network_id, share_id)
		`),
		newSqlMigration(`
			CREATE INDEX network_bridge_share_invited_network_id ON network_bridge_share (invited_network_id, share_id) WHERE invited_network_id IS NOT NULL
		`),
	}
}

// MG6's part for the groups at a team's sign-in provider (§7.6,
// model/network_directory_group_model.go): each group that SCIM or a member's
// sign-in told of, and who is in it or left it. Metadata alone, which gives nobody
// anything: a role follows a group by the team's signed policy and log.
func sidecarMg6DirectoryGroupMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE network_directory_group (
				group_id uuid NOT NULL,
				network_id uuid NOT NULL,
				source varchar(16) NOT NULL,
				idp_id uuid NULL,
				external_id varchar(256) NOT NULL,
				name varchar(256) NOT NULL,
				create_time timestamp NOT NULL,

				PRIMARY KEY (group_id)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_directory_group_network_id ON network_directory_group (network_id, group_id)
		`),
		// one row of a group that an IdP's sign-ins tell of
		newSqlMigration(`
			CREATE UNIQUE INDEX network_directory_group_idp_id ON network_directory_group (idp_id, external_id) WHERE idp_id IS NOT NULL
		`),
		// user_ref is a member's id, or a queued user_create's change_id with the
		// address that it was created with
		newSqlMigration(`
			CREATE TABLE network_directory_group_member (
				group_id uuid NOT NULL,
				user_ref uuid NOT NULL,
				network_id uuid NOT NULL,
				email varchar(256) NULL,
				is_in bool NOT NULL,
				change_time timestamp NOT NULL,

				PRIMARY KEY (group_id, user_ref)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_directory_group_member_network_id ON network_directory_group_member (network_id, group_id)
		`),
	}
}

// MG6's part for a team's own keys at its IdP (§7.6's private_key_jwt): the pairs
// api signs a team's client assertions with. A key is next until use_time, used
// until end_time is set, and published until then, a day on.
func sidecarMg6IdpKeyMigrations() []any {
	return []any{
		// private_key_ciphertext is the PKCS #8 key sealed under the vault key
		// that seals client secrets, bound to its row; public_key is the DER
		// SubjectPublicKeyInfo
		newSqlMigration(`
			CREATE TABLE network_idp_key (
				key_id uuid NOT NULL,
				network_id uuid NOT NULL,
				private_key_ciphertext bytea NOT NULL,
				public_key bytea NOT NULL,
				create_time timestamp NOT NULL,
				use_time timestamp NULL,
				end_time timestamp NULL,

				PRIMARY KEY (network_id, key_id)
			)
		`),
		// a team signs with one key, and one more waits
		newSqlMigration(`
			CREATE UNIQUE INDEX network_idp_key_used ON network_idp_key (network_id) WHERE use_time IS NOT NULL AND end_time IS NULL
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_idp_key_next ON network_idp_key (network_id) WHERE use_time IS NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_idp_key_end_time ON network_idp_key (end_time, key_id) WHERE end_time IS NOT NULL
		`),
	}
}

// MG6's part for a network with many devices: the order that people read its
// devices in, the last signed in first, a page at a time
// (model/network_client_list_recent.go). Without it each page sorts all of the
// network's devices.
func sidecarMg6ClientListMigrations() []any {
	return []any{
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS network_client_top_level_auth_time`,
			`CREATE INDEX CONCURRENTLY network_client_top_level_auth_time ON network_client (network_id, auth_time, client_id) WHERE active = true AND source_client_id IS NULL`,
			`CREATE INDEX network_client_top_level_auth_time ON network_client (network_id, auth_time, client_id) WHERE active = true AND source_client_id IS NULL`,
		),
	}
}

// MG6's §17 part, the last of its steps: what each network of a share signed of it (model/network_share_statement_model.go;
// owner decision 1593). One row for each side of a share, and one for each of that network's devices the statement names,
// so the contract gate asks a pair with one indexed read. Ids, times and the signed bytes alone: which networks share,
// which of their devices do and until when. Both go with the share's row. Nothing reads them unless the binary links MG6
// (server.SidecarMg6Linked).
func sidecarMg6ShareStatementMigrations() []any {
	return []any{
		// network_id is the side's own network: the sharing one where given, else the invited one
		newSqlMigration(`
			CREATE TABLE network_bridge_share_statement (
				share_id uuid NOT NULL REFERENCES network_bridge_share (share_id) ON DELETE CASCADE,
				given bool NOT NULL,
				network_id uuid NOT NULL,
				signer_sidecar_id uuid NOT NULL,
				log_version bigint NOT NULL,
				issue_time timestamp NOT NULL,
				statement bytea NOT NULL,

				PRIMARY KEY (share_id, given)
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_bridge_share_statement_network_id ON network_bridge_share_statement (network_id, share_id)
		`),
		newSqlMigration(`
			CREATE TABLE network_bridge_share_device (
				share_id uuid NOT NULL,
				given bool NOT NULL,
				sidecar_id uuid NOT NULL,
				end_time timestamp NOT NULL,

				PRIMARY KEY (share_id, given, sidecar_id),
				FOREIGN KEY (share_id, given) REFERENCES network_bridge_share_statement (share_id, given) ON DELETE CASCADE
			)
		`),
	}
}

// MG6's §20 part, in §19.7's order: transfer_balance.tier, transfer_balance's
// team_credit index, built concurrently, stripe_meter_report and
// team_subscription (QUOTA's tasks).
func sidecarMg6QuotaMigrations() []any {
	return []any{
		// §20.5's Source (QUOTA-M6-01): the Team grant's mark, 'team' on the
		// period's grant and NULL on every other balance, the credit line
		// included, so pro readers stay right and only NetworkTierOf reads it.
		// Nullable with no default, so adding it rewrites no row. Catalog-only,
		// but every balance query queues behind ADD COLUMN's lock, so its wait
		// is bounded as grant_kind's was; a migrate that times out is re-run.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE transfer_balance ADD COLUMN tier varchar(16) NULL
		`),
		// §20.9's draw order (D-QUOTA-9; QUOTA-M4-02): the escrow keyset pages
		// order and key by the team_credit flag first, so each page stays one
		// index scan with no sort, beside today's
		// transfer_balance_active_network_end_start_id, which the gate-off
		// pages keep using. The flag's expression is the queries' text
		// exactly (model.escrowDrawCreditSql), or the planner sorts. Built
		// concurrently on the existing table; mutable amounts stay out of
		// INCLUDE, as today's index's comment says, so a reservation update
		// adds no covering-index work. The escrow_draw_order gate reads false
		// until this group links, so nothing pages on the index before it is
		// built.
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS transfer_balance_active_network_credit_end_start_id`,
			`CREATE INDEX CONCURRENTLY transfer_balance_active_network_credit_end_start_id ON transfer_balance (network_id, (grant_kind IS NOT DISTINCT FROM 'team_credit'), end_time, start_time, balance_id) WHERE active`,
			`CREATE INDEX transfer_balance_active_network_credit_end_start_id ON transfer_balance (network_id, (grant_kind IS NOT DISTINCT FROM 'team_credit'), end_time, start_time, balance_id) WHERE active`,
		),
		// §20.9's Meters (QUOTA-M6-03, QUOTA-M6-04): one row per (network,
		// meter, closed UTC day, version), value in the meter's whole unit,
		// identifier SHA-256(network_id || meter || usage_day || version) in
		// hex, the send's state with its attempts and next try, kept 13 months
		// (§2.8 api-13)
		newSqlMigration(`
			CREATE TABLE stripe_meter_report (
				network_id uuid NOT NULL,
				meter varchar(32) NOT NULL,
				usage_day date NOT NULL,
				version integer NOT NULL CHECK (version >= 1),
				identifier varchar(64) NOT NULL,
				value bigint NOT NULL CHECK (value >= 0),
				state varchar(16) NOT NULL,
				attempts integer NOT NULL DEFAULT 0,
				next_time timestamp NOT NULL,

				PRIMARY KEY (network_id, meter, usage_day, version)
			)
		`),
		// the sender's page: the rows whose outcome is not known yet, by when
		// each is due
		newSqlMigration(`
			CREATE INDEX stripe_meter_report_due ON stripe_meter_report (next_time, network_id, meter, usage_day, version) WHERE state IN ('queued', 'sending', 'uncertain')
		`),
		// the 13 months' retention sweeps by day
		newSqlMigration(`
			CREATE INDEX stripe_meter_report_usage_day ON stripe_meter_report (usage_day)
		`),
		// §20.9's Post-paid (owner decision 199; QUOTA-M6-07): each Team's
		// Stripe subscription, written at its first invoice.paid and ended at
		// customer.subscription.deleted or by the reconciler, kept once ended
		// until its network is deleted (§2.8 api-13)
		newSqlMigration(`
			CREATE TABLE team_subscription (
				network_id uuid NOT NULL,
				subscription_id varchar(128) NOT NULL,
				customer_id varchar(128) NOT NULL,
				anchor_time timestamp NOT NULL,
				start_time timestamp NOT NULL,
				end_time timestamp NULL,

				PRIMARY KEY (network_id, subscription_id)
			)
		`),
		// one live subscription a network, which is also the job's and the
		// reconciler's page of live subscriptions by network
		newSqlMigration(`
			CREATE UNIQUE INDEX team_subscription_live ON team_subscription (network_id) WHERE end_time IS NULL
		`),
		// §20.9's seats (owner decisions 911, 922, 930): what each subscription pays for, whoever
		// bills it. seat_count is paid now, next_seat_count is what Stripe bills from the next period
		// on if it renews, so a removed seat stays until then; a Team's seats are the sum of its rows
		// in window. refunded_seat_count is those of this period whose payment went back. end_time is NULL
		// while Stripe renews it, and the paid period's end with its grace for a store's, moved on
		// by each renewal. A Team with no row was made before seats were sold and keeps its terms.
		// subscription_ref is Stripe's subscription, the App Store's original transaction, the
		// SHA-256 of Play's purchase token, or an x402 settlement
		newSqlMigration(`
			CREATE TABLE team_seat (
				market varchar(32) NOT NULL,
				subscription_ref varchar(256) NOT NULL,
				network_id uuid NOT NULL,
				product_id varchar(128) NULL,
				base_seat_count integer NOT NULL CHECK (base_seat_count >= 0),
				seat_count integer NOT NULL CHECK (seat_count >= 1),
				next_seat_count integer NOT NULL CHECK (next_seat_count >= 0),
				refunded_seat_count integer NOT NULL DEFAULT 0 CHECK (refunded_seat_count >= 0),
				year_term bool NOT NULL,
				renews bool NOT NULL,
				start_time timestamp NOT NULL,
				period_start_time timestamp NOT NULL,
				period_end_time timestamp NOT NULL,
				end_time timestamp NULL,

				PRIMARY KEY (market, subscription_ref)
			)
		`),
		newSqlMigration(`
			CREATE INDEX team_seat_network_id ON team_seat (network_id, start_time)
		`),
		// one row per data grant of those seats, so a renewal, the daily job and a redelivered
		// event grant a month once: grant_ref is the month's start, or 'seat:' and the change that
		// added seats inside it
		newSqlMigration(`
			CREATE TABLE team_seat_grant (
				network_id uuid NOT NULL,
				market varchar(32) NOT NULL,
				subscription_ref varchar(256) NOT NULL,
				grant_ref varchar(64) NOT NULL,
				balance_id uuid NOT NULL,
				seat_count integer NOT NULL,

				PRIMARY KEY (network_id, market, subscription_ref, grant_ref)
			)
		`),
		// a change of the seats Stripe bills, claimed before Stripe is asked, so two admins never
		// both change it and a crash is finished from what Stripe holds
		newSqlMigration(`
			CREATE TABLE team_seat_change (
				change_id uuid NOT NULL,
				network_id uuid NOT NULL,
				subscription_ref varchar(256) NOT NULL,
				from_seat_count integer NOT NULL,
				to_seat_count integer NOT NULL,
				user_id uuid NOT NULL,
				create_time timestamp NOT NULL,
				finish_time timestamp NULL,

				PRIMARY KEY (change_id)
			)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX team_seat_change_open ON team_seat_change (network_id) WHERE finish_time IS NULL
		`),
		// owner decision 929: a member who joined while every paid seat was taken waits
		// for one, with no access; invited_role is the role the invite named, until the config repo
		// gives the member its role, so an invited Auditor never takes a seat; seat_wait_pending is
		// what pending becomes when the seat comes. It may change while the member waits, as an
		// admin's admission clears it, so it is read then and never copied
		newSqlMigration(`
			ALTER TABLE network_member
				ADD COLUMN seat_wait_time timestamp NULL,
				ADD COLUMN seat_wait_pending bool NOT NULL DEFAULT false,
				ADD COLUMN invited_role varchar(32) NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_member_seat_wait_time ON network_member (network_id, seat_wait_time, member_id) WHERE seat_wait_time IS NOT NULL
		`),
	}
}

// MG7 (§19.7): what M7 first reads ungated.
func sidecarMg7Migrations() []any {
	return slices.Concat(
		sidecarMg7MailMigrations(),
		[]any{
			// the group's marker (SidecarMg7Linked); it changes nothing
			newCodeMigration(sidecarMg7MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG7's §15 part: mail_network, mail_network_off, mail_host_key, mail_direct_mx
// and the hourly partitioned mail_connection_record (MAIL-M7-21), §15.15's five
// tables exactly. Every column is one of §2.8's mx-2 or mx-3 (I-18); states and
// results are varchar, never ENUM. No column holds a sender's address, a
// burner label or any per-network mail address (owner decisions 32, 34); the
// one address here is a Team's own direct-MX receiver, which mx-3 names and
// §12.8 publishes in an A or AAAA record anyway. Nothing reads these tables
// unless the binary links MG7 (server.SidecarMg7Linked).
func sidecarMg7MailMigrations() []any {
	return []any{
		// mail-enabled networks (mx-3): POST /mail/enable writes the row, and
		// create_time starts §14.7's 24 h send gate. The row goes when mail is
		// turned off or its network is deleted.
		newSqlMigration(`
			CREATE TABLE mail_network (
				network_id uuid NOT NULL,
				create_time timestamp NOT NULL,

				PRIMARY KEY (network_id)
			)
		`),

		// networks whose mail an Owner or Admin turned off for everybody
		// (mx-3; owner decision 1257): who and when, so that only an Owner's or
		// Admin's own act turns it on again. A network has this row or
		// mail_network's, never both. It goes when mail is turned on again or
		// the network is deleted; who goes with that person's account.
		newSqlMigration(`
			CREATE TABLE mail_network_off (
				network_id uuid NOT NULL,
				user_id uuid NULL,
				off_time timestamp NOT NULL,

				PRIMARY KEY (network_id)
			)
		`),

		// receivers' mail host keys (mx-3), one row per key a receiver
		// published for a host, mx or mx.<scope>, through POST /dns/key-record,
		// whose TLSA 3 1 1 names it. state is published or retired; a retired
		// row goes 30 days after retire_time.
		newSqlMigration(`
			CREATE TABLE mail_host_key (
				network_id uuid NOT NULL,
				host varchar(66) NOT NULL,
				receiver_sidecar_id uuid NOT NULL,
				spki_sha256 bytea NOT NULL,
				state varchar(16) NOT NULL,
				publish_time timestamp NOT NULL,
				retire_time timestamp NULL,

				PRIMARY KEY (network_id, host, receiver_sidecar_id, spki_sha256)
			)
		`),
		// the route projection's receivers of a host, newest first
		// (plan-MAIL-hints #2)
		newSqlMigration(`
			CREATE INDEX mail_host_key_network_state ON mail_host_key (network_id, state, publish_time)
		`),
		// a removed receiver's keys, retired with it (I-15)
		newSqlMigration(`
			CREATE INDEX mail_host_key_receiver_sidecar_id ON mail_host_key (receiver_sidecar_id)
		`),
		// the 30-day sweep
		newSqlMigration(`
			CREATE INDEX mail_host_key_retire_time ON mail_host_key (retire_time) WHERE retire_time IS NOT NULL
		`),

		// a Team's direct MX (mx-3; owner decisions 33, 98): up to two of the
		// network's mail indexers answering TCP 25 themselves, each address the
		// text of a public unicast address. state is pending, verified or
		// failing; verify_time is the last probe that passed. A row goes on
		// DELETE or its receiver's removal.
		newSqlMigration(`
			CREATE TABLE mail_direct_mx (
				network_id uuid NOT NULL,
				receiver_sidecar_id uuid NOT NULL,
				address varchar(45) NOT NULL,
				state varchar(16) NOT NULL,
				verify_time timestamp NULL,

				PRIMARY KEY (network_id, receiver_sidecar_id, address)
			)
		`),
		// a removed receiver's rows (I-15)
		newSqlMigration(`
			CREATE INDEX mail_direct_mx_receiver_sidecar_id ON mail_direct_mx (receiver_sidecar_id)
		`),

		// the router's sessions (mx-2), one row each for a session whose SNI
		// named a network (plan-MAIL-small-readings #3), in 10 s batches off the
		// connection path: receiving network, start, bytes and a result word,
		// no sender address and no burner label. Hourly partitions of
		// start_time, unlogged, which the registry creates ahead and work.Mail-
		// Retention retires at 24 h once any §21.9 hold has copied its network's
		// rows (model/mail_connection_record_model.go). No row has an identity
		// of its own, so the table has no primary key.
		newSqlMigration(`
			CREATE TABLE mail_connection_record (
				network_id uuid NOT NULL,
				start_time timestamp NOT NULL,
				byte_count bigint NOT NULL,
				result varchar(32) NOT NULL
			) PARTITION BY RANGE (start_time)
		`),
		// one network's rows: abuse joins, per-network caps and a hold's copy
		newSqlMigration(`
			CREATE INDEX mail_connection_record_network_id ON mail_connection_record (network_id, start_time)
		`),
	}
}

// MG8 (§19.7): what M8 first reads ungated.
func sidecarMg8Migrations() []any {
	return slices.Concat(
		sidecarMg8TeamMigrations(),
		sidecarMg8PushMigrations(),
		[]any{
			// the group's marker (SidecarMg8Linked); it changes nothing
			newCodeMigration(sidecarMg8MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG8's §7 part: network_client_owner.forward_only (TEAM-M2-20; owner decision 197; §2.8 api-4), the mark of a
// sidecar's forwarding client, which narrows its routes and its exchange to the config's read (§7.4, §7.8). Set at
// the mint and deleted with its client, as the row's other marks are. Nullable, so MG0's inserts keep working
// and NULL reads as unmarked. Nothing reads it unless the binary links MG8 (server.SidecarMg8Linked): the mark,
// its allowlist and its exchange rule are TEAM-M8-02's.
func sidecarMg8TeamMigrations() []any {
	return []any{
		// Catalog-only, its lock's wait bounded as MG0's are: every marked client's request reads this table.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_client_owner ADD COLUMN forward_only bool NULL
		`),
	}
}

// MG8's §18 part: sidecar_push_token (SDK-M8-09), §18.7's step 0 and §18.15's table exactly. Every column
// is one of §2.8 api-6's: a client's APNs or FCM token and platform, its row's revision, the Redis hash
// slot of its {scp_<C>} tag, when the row last changed and, after the client's removal, when it was
// removed. One row per client and no foreign key: each path that removes a client tombstones its row in
// that transaction (model.TombstonePushTokenInTx), and taskworker deletes it 24 h after the removal. A
// tombstone keeps client_id, rev and slot, and no platform or token. Nothing reads it unless the binary
// links MG8 (server.SidecarMg8Linked).
func sidecarMg8PushMigrations() []any {
	return []any{
		// rev: a new row's starts at its insert's time in milliseconds, each change adds one in the
		// statement that makes it, and §19.10's restore adds 2^32, always below 2^53 (§18.7). platform
		// is apns or fcm, and both it and token are null on a tombstone.
		newSqlMigration(`
			CREATE TABLE sidecar_push_token (
				client_id uuid NOT NULL,
				platform varchar(8) NULL,
				token text NULL,
				rev bigint NOT NULL,
				update_time timestamp NOT NULL,
				removed_time timestamp NULL,
				slot integer NOT NULL,

				PRIMARY KEY (client_id),
				CHECK ((platform IS NULL) = (token IS NULL)),
				CHECK (removed_time IS NULL OR token IS NULL),
				CHECK (0 < rev AND rev < 9007199254740992),
				CHECK (0 <= slot AND slot < 16384)
			)
		`),
		// §18.7's step 5: a slot's rows, read by a client_id cursor
		newSqlMigration(`
			CREATE INDEX sidecar_push_token_slot ON sidecar_push_token (slot, client_id)
		`),
		// §18.7's step 6: the rows changed since a time, read by an (update_time, client_id) cursor
		newSqlMigration(`
			CREATE INDEX sidecar_push_token_update_time ON sidecar_push_token (update_time, client_id)
		`),
		// the deletion 24 h after a client's removal
		newSqlMigration(`
			CREATE INDEX sidecar_push_token_removed_time ON sidecar_push_token (removed_time, client_id) WHERE removed_time IS NOT NULL
		`),
	}
}

// MG9 (§19.7): what M9 first reads ungated.
func sidecarMg9Migrations() []any {
	return slices.Concat(
		sidecarMg9SmtpMigrations(),
		[]any{
			// the group's marker (SidecarMg9Linked); it changes nothing
			newCodeMigration(sidecarMg9MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG9's §14 part: smtp_send, smtp_halt and smtp_dkim_key (SMTP-M9-18), the rest
// of §14.14's tables after MG5's report tables (plan-SMTP-report-intake-home).
// Every column is one of §2.8's smtp-3, smtp-4 or smtp-6 (I-18): a send keeps
// the MX host and never its IP, and no table holds a recipient, a third-party
// address, a subject, a record length or a key that opens a session
// (D-SMTP-10). Results, triggers, states and algorithms are varchar, never
// ENUM. smtp_send is the only partitioned table here, daily by send_day: the
// registry makes leaves ahead and an insert that finds none makes its day's
// (model/smtp_send_model.go), and SMTP-M9-17's retention takes a day at 30 days
// once §21.9's holds have copied their networks' rows. Nothing reads these
// tables unless the binary links MG9 (server.SidecarMg9Linked).
func sidecarMg9SmtpMigrations() []any {
	return []any{
		// one send record (smtp-3), written after its connection ends: send_id
		// is the 12 random octets X-UR-Ref carries, send_day the UTC day the
		// connection started, which keys its partition. sending_address is the
		// edge's own lb address, never a third party's; mx_host the MX's name.
		// message_id_hash is SHA-256 of the proven Message-ID, x_ur_ref_key_id
		// the X-UR-Ref key's id, recipient_count and message_byte_count Z4's
		// proven counts, tls_version the IANA value and tls_level §14.4's 1 to
		// 4. retry_of_send_id names the send a preamble retried. The primary
		// key makes a batch's retry insert nothing twice.
		newSqlMigration(`
			CREATE TABLE smtp_send (
				send_day date NOT NULL,
				send_id bytea NOT NULL,
				network_id uuid NOT NULL,
				client_id uuid NOT NULL,
				sending_address inet NOT NULL,
				recipient_domain varchar(253) NOT NULL,
				mx_host varchar(253) NOT NULL,
				start_time timestamp NOT NULL,
				end_time timestamp NOT NULL,
				byte_count bigint NOT NULL,
				message_id_hash bytea NULL,
				x_ur_ref_key_id smallint NOT NULL,
				recipient_count bigint NOT NULL,
				message_byte_count bigint NOT NULL,
				tls_version integer NOT NULL,
				tls_level smallint NOT NULL,
				result varchar(32) NOT NULL,
				retry_of_send_id bytea NULL,

				PRIMARY KEY (send_day, send_id),
				CHECK (send_day = start_time::date)
			) PARTITION BY RANGE (send_day)
		`),
		// SmtpJoinKey's four selective fields (§14.8's joins): a verified
		// X-UR-Ref's send id, a reported Message-ID's hash, the network whose
		// selector signed, and the last-hop Received address in a window, the
		// network's also serving RecipientCount and the RUA reconciliation
		newSqlMigration(`
			CREATE INDEX smtp_send_send_id ON smtp_send (send_id)
		`),
		newSqlMigration(`
			CREATE INDEX smtp_send_message_id_hash ON smtp_send (message_id_hash) WHERE message_id_hash IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX smtp_send_network_id ON smtp_send (network_id, start_time)
		`),
		newSqlMigration(`
			CREATE INDEX smtp_send_sending_address ON smtp_send (sending_address, start_time)
		`),

		// a halt (smtp-4; D-SMTP-9): the network, or one burner label of it,
		// the §14.8 trigger and the report's arrival, from which it holds 24 h.
		// A halt set again under its id replaces the row. Kept 13 months.
		newSqlMigration(`
			CREATE TABLE smtp_halt (
				halt_id uuid NOT NULL,
				network_id uuid NOT NULL,
				label varchar(63) NULL,
				trigger varchar(32) NOT NULL,
				start_time timestamp NOT NULL,

				PRIMARY KEY (halt_id)
			)
		`),
		// the edges' 60 s reload of the halts still holding, and the 13-month
		// retention cursor
		newSqlMigration(`
			CREATE INDEX smtp_halt_start_time ON smtp_halt (start_time)
		`),
		// one network's halts: GET /smtp/status and §14.8's 3 halts in 30 days
		newSqlMigration(`
			CREATE INDEX smtp_halt_network_id ON smtp_halt (network_id, start_time)
		`),

		// a sending sidecar's DKIM public key under its opaque selector at its
		// d= (smtp-6; owner decision 36), a network's or a replying burner's,
		// both lowercase. algorithm is rsa-sha256 or ed25519-sha256, public_key
		// the DER SubjectPublicKeyInfo or the 32 Ed25519 octets. state is
		// published, retired (rotated out and still in DNS for 7 days) or
		// removed (out of DNS): retire_time is when it was rotated out or its
		// sidecar removed, remove_time when it left DNS, from which the row
		// keeps 30 days so late reports still check against it (§14.14).
		newSqlMigration(`
			CREATE TABLE smtp_dkim_key (
				selector varchar(63) NOT NULL,
				domain varchar(253) NOT NULL,
				network_id uuid NOT NULL,
				sidecar_id uuid NOT NULL,
				algorithm varchar(32) NOT NULL,
				public_key bytea NOT NULL,
				state varchar(16) NOT NULL,
				publish_time timestamp NOT NULL,
				retire_time timestamp NULL,
				remove_time timestamp NULL,

				PRIMARY KEY (selector, domain)
			)
		`),
		// a network's selectors, counted against dns_dkim_selectors
		newSqlMigration(`
			CREATE INDEX smtp_dkim_key_network_id ON smtp_dkim_key (network_id, state)
		`),
		// a removed sidecar's selectors, deleted from DNS in its removal's write
		// (I-15)
		newSqlMigration(`
			CREATE INDEX smtp_dkim_key_sidecar_id ON smtp_dkim_key (sidecar_id)
		`),
		// key expiry's two clocks: out of DNS 7 days after retiring, and the
		// row's end 30 days after that
		newSqlMigration(`
			CREATE INDEX smtp_dkim_key_retire_time ON smtp_dkim_key (retire_time) WHERE retire_time IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX smtp_dkim_key_remove_time ON smtp_dkim_key (remove_time) WHERE remove_time IS NOT NULL
		`),
	}
}

// MG-C1, DESIGN-COMPUTE §14.4's ledger (M12), after MG9: PostgreSQL 15's floor first, since its rollups use UNIQUE
// NULLS NOT DISTINCT, so db migrate on an older database fails before anything of the group applies; then BAL's part,
// every table of §14.4's MG-C1 row, compute_terms among them; then CARCH's, §17.2's operator hold.
func sidecarMgC1Migrations() []any {
	return slices.Concat(
		[]any{
			computeRequirePostgres15(),
		},
		sidecarMgC1LedgerMigrations(),
		sidecarMgC1AbuseHoldMigrations(),
		[]any{
			// the group's marker (SidecarMgC1Linked); it changes nothing
			newCodeMigration(sidecarMgC1MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG-C1's §9.4 part, BAL's: registered from sidecar/model's own files (CONTRACTS C-30), empty until BAL lands it.
func sidecarMgC1LedgerMigrations() []any {
	return sidecarComputeMigrationValues(model.ComputeMigrationPart(model.ComputeMigrationGroupC1, model.ComputeMigrationOwnerBal))
}

// MG-C1's §17.2 part, CARCH's: compute_abuse_hold, an operator's suspension of a network's compute, registered from
// sidecar/model (C-30; CARCH-M12-01), under compute-3 (QD-1438).
func sidecarMgC1AbuseHoldMigrations() []any {
	return sidecarComputeMigrationValues(model.ComputeMigrationPart(model.ComputeMigrationGroupC1, model.ComputeMigrationOwnerCarch))
}

// MG-C2, §14.4's providers (M12), after MG-C1.
func sidecarMgC2Migrations() []any {
	return slices.Concat(
		sidecarMgC2ProviderMigrations(),
		sidecarMgC2CatalogMigrations(),
		sidecarMgC2GammaMigrations(),
		sidecarMgC2SearchMigrations(),
		[]any{
			// the group's marker (SidecarMgC2Linked); it changes nothing
			newCodeMigration(sidecarMgC2MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG-C2's §4 part, PROV's: compute_provider and compute_provider_price, registered from sidecar/model (C-30).
func sidecarMgC2ProviderMigrations() []any {
	return sidecarComputeMigrationValues(model.ComputeMigrationPart(model.ComputeMigrationGroupC2, model.ComputeMigrationOwnerProv))
}

// MG-C2's §6.3 part, INFER's: compute_catalog_version, the remote catalog's published versions, which read the
// provider tables before it, registered from sidecar/model (C-30; compute-plan-catalog-versions, QD-1237).
func sidecarMgC2CatalogMigrations() []any {
	return sidecarComputeMigrationValues(model.ComputeMigrationPart(model.ComputeMigrationGroupC2, model.ComputeMigrationOwnerInfer))
}

// MG-C2's §10 part, GAMMA's: compute_provider_ledger, compute_gamma_deposit and compute_gamma_op, registered from
// sidecar/model (C-30).
func sidecarMgC2GammaMigrations() []any {
	return sidecarComputeMigrationValues(model.ComputeMigrationPart(model.ComputeMigrationGroupC2, model.ComputeMigrationOwnerGamma))
}

// MG-C2's §21 part, SRCH's: compute_search_outcome_hour and compute_search_flag, registered from sidecar/model (C-30).
func sidecarMgC2SearchMigrations() []any {
	return sidecarComputeMigrationValues(model.ComputeMigrationPart(model.ComputeMigrationGroupC2, model.ComputeMigrationOwnerSrch))
}

// MG-C3, §14.4's enclaves (M14), after MG-C2.
func sidecarMgC3Migrations() []any {
	return slices.Concat(
		sidecarMgC3EnclaveMigrations(),
		[]any{
			// the group's marker (SidecarMgC3Linked); it changes nothing
			newCodeMigration(sidecarMgC3MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG-C3's §11 part, ENC's: compute_enclave and compute_enclave_event, registered from sidecar/model (C-30).
func sidecarMgC3EnclaveMigrations() []any {
	return sidecarComputeMigrationValues(model.ComputeMigrationPart(model.ComputeMigrationGroupC3, model.ComputeMigrationOwnerEnc))
}

// A ledger follow-up appended to preserve the migration identities already recorded on pending databases.
// Register it with the ledger migrations before deploying readers that require the acknowledgement.
func sidecarComputeProjectionRecoveryMigrations() []any {
	return []any{
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE compute_op ADD COLUMN projection_dropped boolean
		`),
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS compute_op_pending_projection_drop`,
			`CREATE INDEX CONCURRENTLY compute_op_pending_projection_drop ON compute_op (state, shard, network_id, op_key) WHERE projection_dropped IS NOT TRUE`,
			`CREATE INDEX compute_op_pending_projection_drop ON compute_op (state, shard, network_id, op_key) WHERE projection_dropped IS NOT TRUE`,
		),
	}
}

// Append the MG5 follow-up so databases with earlier pending migrations keep their recorded versions.
func sidecarAbuseFlaggerAttributionMigrations() []any {
	return []any{
		// NULL is a legacy action from a writer without attribution. New writers use the flagger's ID
		// for a keyed host kill and an empty string for actions taken without a flagger.
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE abuse_action ADD COLUMN flagger_id varchar(16) NULL
		`),
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS abuse_action_flagger_kill_window`,
			`CREATE INDEX CONCURRENTLY abuse_action_flagger_kill_window ON abuse_action (flagger_id, create_time, case_id) WHERE kind = 'host_kill' AND by_machine AND flagger_id IS DISTINCT FROM ''`,
			`CREATE INDEX abuse_action_flagger_kill_window ON abuse_action (flagger_id, create_time, case_id) WHERE kind = 'host_kill' AND by_machine AND flagger_id IS DISTINCT FROM ''`,
		),
		newCodeMigration(sidecarAbuseFlaggerAttributionMigrationId, func(ctx context.Context) {}),
	}
}

// Append the ledger's index so the prune checks for unbooked work by account, across every shard.
func sidecarComputeRollupMigrations() []any {
	return []any{
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS compute_op_network_state`,
			`CREATE INDEX CONCURRENTLY compute_op_network_state ON compute_op (network_id, state)`,
			`CREATE INDEX compute_op_network_state ON compute_op (network_id, state)`,
		),
	}
}

// Append the MG5 mail tables and their MG6 domain state after the existing pending
// tail. A new binary reads them only once both halves have applied (§15.9.1).
func sidecarMg5MailDnsMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE mail_dns_check (
				network_id uuid NOT NULL,
				domain varchar(253) NOT NULL,
				owner varchar(256) NOT NULL,
				rrtype varchar(16) NOT NULL,
				kind varchar(16) NOT NULL,
				state varchar(16) NOT NULL,
				reason varchar(64) NOT NULL,
				want text NOT NULL,
				have text NOT NULL,
				first_fail_time timestamp NULL,
				last_check_time timestamp NOT NULL,
				last_pass_time timestamp NULL,
				fail_count integer NOT NULL,
				fixed_time timestamp NULL,
				fixed_by varchar(8) NULL,
				grace_until timestamp NULL,
				cache_seconds integer NOT NULL DEFAULT 0,
				depart_time timestamp NULL,
				repair_kind varchar(32) NULL,
				repair_pass timestamp NULL,
				PRIMARY KEY (network_id, domain, owner, rrtype)
			)
		`),
		newSqlMigration(`
			CREATE INDEX mail_dns_check_depart ON mail_dns_check (depart_time, network_id, domain) WHERE depart_time IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX mail_dns_check_repairs ON mail_dns_check (repair_pass, repair_kind, network_id) WHERE repair_kind IS NOT NULL
		`),
		newSqlMigration(`
			CREATE TABLE smtp_dmarc_source (
				network_id uuid NOT NULL,
				domain varchar(253) NOT NULL,
				day date NOT NULL,
				reporter varchar(253) NOT NULL,
				source_prefix cidr NOT NULL,
				dmarc_pass boolean NOT NULL,
				dkim_pass boolean NOT NULL,
				spf_pass boolean NOT NULL,
				override_reason varchar(32) NOT NULL,
				message_count bigint NOT NULL CHECK (message_count > 0),
				CHECK (masklen(source_prefix) = CASE family(source_prefix) WHEN 4 THEN 24 ELSE 48 END),
				PRIMARY KEY (network_id, domain, day, reporter, source_prefix, dmarc_pass, dkim_pass, spf_pass, override_reason)
			)
		`),
		newSqlMigration(`
			CREATE INDEX smtp_dmarc_source_age ON smtp_dmarc_source (day, network_id)
		`),
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_domain
				ADD COLUMN mail_delegation varchar(16) NULL,
				ADD COLUMN mail_delegation_time timestamp NULL,
				ADD COLUMN dns_provider_id varchar(253) NULL,
				ADD COLUMN dmarc_management varchar(16) NULL,
				ADD COLUMN dmarc_floor text NULL,
				ADD COLUMN dmarc_step text NULL,
				ADD COLUMN dmarc_since timestamp NULL,
				ADD COLUMN dmarc_hold varchar(128) NULL,
				ADD COLUMN mail_poll_until timestamp NULL
		`),
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_dns_zone
				ADD COLUMN mail_records_due timestamp NULL,
				ADD COLUMN mail_records_request timestamp NULL,
				ADD COLUMN mail_records_backfilled timestamp NULL,
				ADD COLUMN mail_policy_change timestamp NULL
		`),
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS network_dns_zone_records_due`,
			`CREATE INDEX CONCURRENTLY network_dns_zone_records_due ON network_dns_zone (mail_records_due, network_id, root)`,
			`CREATE INDEX network_dns_zone_records_due ON network_dns_zone (mail_records_due, network_id, root)`,
		),
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS network_dns_zone_records_backfill`,
			`CREATE INDEX CONCURRENTLY network_dns_zone_records_backfill ON network_dns_zone (network_id, root) WHERE mail_records_backfilled IS NULL`,
			`CREATE INDEX network_dns_zone_records_backfill ON network_dns_zone (network_id, root) WHERE mail_records_backfilled IS NULL`,
		),
		newCodeMigration(sidecarMailDnsMigrationId, func(ctx context.Context) {}),
	}
}

// QD-2239. Existing rows and writers leave both values null. Only the reserved
// system host keeps a list of MX names and, on withdrawal, a departure instant.
func sidecarMailPolicyMigrations() []any {
	return []any{
		newSqlMigration(`
   ALTER TABLE network_dns_custom_host
    ADD COLUMN mail_policy_mx text[] NULL,
    ADD COLUMN mail_policy_departure timestamp NULL
  `),
		newCodeMigration(sidecarMailPolicyMigrationId, func(ctx context.Context) {}),
	}
}

// An observation belongs to one exact check. Older writers neither create
// history nor leave it behind when they remove a check (QD-2243).
func sidecarMailObservationMigrations() []any {
	return []any{
		newSqlMigration(`
            SET LOCAL lock_timeout = '2s';
            CREATE TABLE mail_dns_observation (
                network_id uuid NOT NULL,
                domain varchar(253) NOT NULL,
                owner varchar(256) NOT NULL,
                rrtype varchar(16) NOT NULL,
                checked_at timestamp NOT NULL,
                result varchar(16) NOT NULL CHECK (result IN (
                    'ok', 'propagating', 'missing', 'wrong', 'unreachable',
                    'bogus', 'by_design', 'note', 'dmarc_weakened'
                )),
                PRIMARY KEY (network_id, domain, owner, rrtype, checked_at),
                FOREIGN KEY (network_id, domain, owner, rrtype)
                    REFERENCES mail_dns_check (network_id, domain, owner, rrtype) ON DELETE CASCADE
            )
        `),
		newSqlMigration(`
            CREATE INDEX mail_dns_observation_age ON mail_dns_observation (checked_at)
        `),
		newCodeMigration(sidecarMailObservationMigrationId, func(ctx context.Context) {}),
	}
}

// The double key a wallet's network registered at its sign-up (DESIGN-MCP §51.5; CO-148, owner decision 821): 1,984
// bytes, whose signature api asks for beside the wallet's own at every way in by that wallet. Null for a wallet that
// registered none, as every row written before the column did.
func sidecarWalletDoubleKeyMigrations() []any {
	return []any{
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_user_auth_wallet ADD COLUMN double_public_key bytea NULL
		`),
		newCodeMigration(sidecarWalletDoubleKeyMigrationId, func(ctx context.Context) {}),
	}
}

// The SCIM user id the team's IdP was answered for the person an invitation is to (§7.6): the join it admits takes it as
// its member_id, so that what the IdP says of that id later is said of the member. The queue keeps a provisioning 7 days
// and an invitation lives up to 30. A membership that was there first has a member_id of its own and keeps the IdP's id
// beside it. Null for a person no IdP provisioned, and for every row written before the column.
func sidecarInviteScimUserMigrations() []any {
	return []any{
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_invite ADD COLUMN scim_user_id uuid NULL;
			ALTER TABLE network_member ADD COLUMN scim_user_id uuid NULL
		`),
		newCodeMigration(sidecarInviteScimUserMigrationId, func(ctx context.Context) {}),
	}
}

// Owner decision 1145. A team pays for its members at other networks' sites until it turns that off. An earlier writer
// makes a team without naming either column, which is then on and was never off. Both are catalog-only additions.
func sidecarTeamChargesMigrations() []any {
	return []any{
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_team
				ADD COLUMN visitor_charges_allowed bool NOT NULL DEFAULT true,
				ADD COLUMN visitor_charges_end_time timestamp NULL
		`),
		newCodeMigration(sidecarTeamChargesMigrationId, func(ctx context.Context) {}),
	}
}

// Owner decision 1446. A suspended member reaches nothing and can be brought back (model/network_member_suspend_model.go);
// removal_wait_time is set beside or instead of suspend_time where the team's identity provider ended the membership and
// the end waits. Both are catalog-only additions, and pending, which every credential check asks, stays the one answer to
// whether a member reaches anything.
func sidecarMemberSuspensionMigrations() []any {
	return []any{
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_member
				ADD COLUMN suspend_time timestamp NULL,
				ADD COLUMN removal_wait_time timestamp NULL
		`),
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS network_member_removal_wait_time`,
			`CREATE INDEX CONCURRENTLY network_member_removal_wait_time ON network_member (network_id, member_id) WHERE removal_wait_time IS NOT NULL`,
			`CREATE INDEX network_member_removal_wait_time ON network_member (network_id, member_id) WHERE removal_wait_time IS NOT NULL`,
		),
		newCodeMigration(sidecarMemberSuspensionMigrationId, func(ctx context.Context) {}),
	}
}

// Owner decision 1504. The day a network's plan ended, whether the person chose it, and since when nothing pays for what
// the network stores with us (model/network_plan_end_model.go). It goes with the network.
func sidecarPlanEndMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE network_plan_end (
				network_id uuid PRIMARY KEY,
				plan_end_time timestamp NULL,
				chosen boolean NULL,
				unpaid_time timestamp NULL
			)
		`),
		newCodeMigration(sidecarPlanEndMigrationId, func(ctx context.Context) {}),
	}
}

// Owner decision 1504, the rest of it. The day our copy of a network's files goes after its plan's end, what was told of
// it and what holds it back, then each mail that told a day, by its key in the account message outbox
// (model/network_plan_end_notice.go). Both belong to one count, network_plan_end's unpaid_time, and go with the network.
func sidecarPlanEndNoticeMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE network_plan_end_deletion (
				network_id uuid PRIMARY KEY,
				unpaid_time timestamp NOT NULL,
				chosen boolean NOT NULL,
				delete_time timestamp NOT NULL,
				byte_count bigint NOT NULL,
				look_time timestamp NULL,
				told_lead_days integer NULL,
				told_time timestamp NULL,
				held_time timestamp NULL,
				held_reason varchar(16) NULL,
				start_time timestamp NULL,
				deleted_time timestamp NULL
			);
			CREATE TABLE network_plan_end_notice (
				network_id uuid NOT NULL,
				message_key varchar(64) NOT NULL,
				unpaid_time timestamp NOT NULL,
				lead_days integer NOT NULL,
				queue_time timestamp NOT NULL,
				sent_time timestamp NULL,
				fail_time timestamp NULL,
				PRIMARY KEY (network_id, message_key)
			);
			CREATE TABLE network_checkout_unpaid (
				network_id uuid NOT NULL,
				checkout_id varchar(255) NOT NULL,
				end_time timestamp NOT NULL,
				PRIMARY KEY (network_id, checkout_id)
			)
		`),
		newCodeMigration(sidecarPlanEndNoticeMigrationId, func(ctx context.Context) {}),
	}
}

// The Services form's three newer kinds of request (model/services_inquiry_model.go): a team's
// network, a self-hosted install, and anything else. A table of its own beside services_lead,
// whose monthly users and budget are required and which the monitor holds to its shipped shape. A
// column stays NULL where that kind is not asked, or the person left it out. The code holds the
// kinds, so a later kind needs no migration.
func servicesInquiryMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE services_inquiry (
				lead_id uuid NOT NULL PRIMARY KEY,
				create_time timestamp NOT NULL,
				inquiry_type varchar(32) NOT NULL,
				name varchar(256) NOT NULL,
				email varchar(256) NOT NULL,
				company varchar(256) NOT NULL,
				team_size text NULL,
				machine_locations text NULL,
				online_services text NULL,
				current_tools text NULL,
				message text NULL,
				notify_time timestamp NULL
			);
			CREATE INDEX services_inquiry_create_time ON services_inquiry (create_time);
		`),
		// the group's marker (ServicesInquiryLinked); it changes nothing
		newCodeMigration(servicesInquiryMigrationId, func(ctx context.Context) {}),
	}
}

// The commands that scripts asked `ur bash` for and that it doesn't have (model/missing_command_model.go; sidecar
// DESIGN-COMPUTE §61.4), by day: how often each was missing, and in how many reports. command_name is one from the
// public list of known commands, or "other" for every name that isn't on it. No row says who reported, or when in the
// day.
func missingCommandMigrations() []any {
	return []any{
		newSqlMigration(`
			CREATE TABLE missing_command_tally (
				tally_day date NOT NULL,
				command_name text NOT NULL,
				missing_count bigint NOT NULL,
				report_count bigint NOT NULL,

				PRIMARY KEY (tally_day, command_name)
			)
		`),
		// the group's marker (MissingCommandLinked); it changes nothing
		newCodeMigration(missingCommandMigrationId, func(ctx context.Context) {}),
	}
}
