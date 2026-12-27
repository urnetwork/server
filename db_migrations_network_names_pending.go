//go:build sidecar_pending

package server

import (
	"context"
)

// The network names' tables (db_migrations_network_names.go; sidecar DESIGN-NAMES.md section 8), appended after the
// other pending groups. It creates tables and their indexes and adds one nullable column, which no running release reads
// or writes, so it is additive (TestSidecarGroupsAreAdditive). Its entries move verbatim at promotion.
func networkNamesMigrations() []any {
	return []any{
		// who let the name go, who alone may take it back while it is held; NULL is nobody
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE network_name_reclaim
				ADD COLUMN network_id uuid NULL
		`),

		// What ties a name to the network that has it: an X account's id, or a person's decision. A name with no row is tied
		// by nothing. network_id is NULL only while a decided name waits, until hold_time, for a claimant to make a network.
		newSqlMigration(`
			CREATE TABLE network_name_binding (
				network_name varchar(256) PRIMARY KEY,
				network_id uuid NULL,
				kind varchar(16) NOT NULL,
				x_user_id varchar(32) NULL,
				x_handle varchar(64) NULL,
				x_account_time timestamp NULL,
				x_check_time timestamp NULL,
				case_id uuid NULL,
				show_handle bool NOT NULL DEFAULT false,
				hold_time timestamp NULL,
				create_time timestamp NOT NULL
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_binding_network_id ON network_name_binding (network_id)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_binding_x_user_id ON network_name_binding (x_user_id) WHERE x_user_id IS NOT NULL
		`),

		// Each time a name left a network or came to one, and why. Kept 13 months.
		newSqlMigration(`
			CREATE TABLE network_name_history (
				history_id uuid PRIMARY KEY,
				network_name varchar(256) NOT NULL,
				from_network_id uuid NULL,
				to_network_id uuid NULL,
				cause varchar(16) NOT NULL,
				claim_id uuid NULL,
				case_id uuid NULL,
				create_time timestamp NOT NULL
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_history_network_name ON network_name_history (network_name, create_time)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_history_from_network_id ON network_name_history (from_network_id, create_time) WHERE from_network_id IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_history_to_network_id ON network_name_history (to_network_id, create_time) WHERE to_network_id IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_history_create_time ON network_name_history (create_time)
		`),
		// the public list of the addresses that came to another network
		newSqlMigration(`
			CREATE INDEX network_name_history_address ON network_name_history (network_name, create_time) WHERE cause = 'address'
		`),

		// A claim made with X. One is open for a name, and one for a network.
		newSqlMigration(`
			CREATE TABLE network_name_claim (
				claim_id uuid PRIMARY KEY,
				network_name varchar(256) NOT NULL,
				claimant_network_id uuid NOT NULL,
				claimant_user_id uuid NOT NULL,
				holder_network_id uuid NULL,
				x_user_id varchar(32) NOT NULL,
				x_handle varchar(64) NOT NULL,
				x_account_time timestamp NOT NULL,
				state varchar(16) NOT NULL,
				reason varchar(16) NOT NULL DEFAULT '',
				next_name varchar(256) NULL,
				objected bool NOT NULL DEFAULT false,
				case_id uuid NULL,
				create_time timestamp NOT NULL,
				move_time timestamp NULL,
				check_time timestamp NOT NULL,
				next_check_time timestamp NULL,
				unread_time timestamp NULL,
				remind_time timestamp NULL,
				review_time timestamp NULL,
				end_time timestamp NULL
			)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_name_claim_open_name ON network_name_claim (network_name) WHERE end_time IS NULL
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_name_claim_open_claimant ON network_name_claim (claimant_network_id) WHERE end_time IS NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_claim_claimant ON network_name_claim (claimant_network_id, create_time)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_claim_holder ON network_name_claim (holder_network_id, create_time) WHERE holder_network_id IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_claim_x_user_id ON network_name_claim (x_user_id, create_time)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_claim_next_check_time ON network_name_claim (next_check_time) WHERE end_time IS NULL
		`),

		// A case about a name: an X claim that a person decides, a claim by rights, or reports. Kept 13 months after close_time.
		newSqlMigration(`
			CREATE TABLE network_name_case (
				case_id uuid PRIMARY KEY,
				kind varchar(16) NOT NULL,
				network_name varchar(256) NOT NULL,
				holder_network_id uuid NULL,
				claimant_network_id uuid NULL,
				claimant_user_id uuid NULL,
				claim_id uuid NULL,
				act_id varchar(64) NULL,
				state varchar(16) NOT NULL,
				reason varchar(16) NOT NULL DEFAULT '',
				ground varchar(16) NOT NULL DEFAULT '',
				mark text NOT NULL DEFAULT '',
				mark_office text NOT NULL DEFAULT '',
				mark_number text NOT NULL DEFAULT '',
				links jsonb NOT NULL DEFAULT '[]',
				claimant_name text NULL,
				represents text NULL,
				contact_email varchar(256) NULL,
				contact_locale varchar(16) NOT NULL DEFAULT '',
				profile_token varchar(64) NULL,
				category varchar(16) NOT NULL DEFAULT '',
				create_time timestamp NOT NULL,
				notice_time timestamp NULL,
				answer_time timestamp NULL,
				extended bool NOT NULL DEFAULT false,
				decide_time timestamp NULL,
				decision varchar(16) NOT NULL DEFAULT '',
				decision_reason text NOT NULL DEFAULT '',
				decision_by uuid NULL,
				decision_at timestamp NULL,
				move_time timestamp NULL,
				moved_time timestamp NULL,
				appeal_time timestamp NULL,
				appeal_by varchar(16) NOT NULL DEFAULT '',
				appeal_text text NOT NULL DEFAULT '',
				appeal_decision varchar(16) NOT NULL DEFAULT '',
				appeal_reason text NOT NULL DEFAULT '',
				appeal_decision_by uuid NULL,
				appeal_decision_at timestamp NULL,
				review_time timestamp NULL,
				review_by uuid NULL,
				close_time timestamp NULL,
				key_time timestamp NULL
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_case_contact_email ON network_name_case (lower(contact_email), create_time) WHERE key_time IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_case_network_name ON network_name_case (network_name, create_time)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_name_case_act_id ON network_name_case (act_id) WHERE act_id IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_case_holder ON network_name_case (holder_network_id, create_time) WHERE holder_network_id IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_case_claimant ON network_name_case (claimant_network_id, create_time) WHERE claimant_network_id IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_case_open ON network_name_case (create_time) WHERE close_time IS NULL
		`),
		newSqlMigration(`
			CREATE INDEX network_name_case_close_time ON network_name_case (close_time) WHERE close_time IS NOT NULL
		`),

		// What was said and done in a case, and who may read it. expire_time deletes a reporter's words.
		newSqlMigration(`
			CREATE TABLE network_name_case_entry (
				entry_id uuid PRIMARY KEY,
				case_id uuid NOT NULL REFERENCES network_name_case (case_id) ON DELETE CASCADE,
				act_id varchar(64) NULL,
				author varchar(16) NOT NULL,
				author_id uuid NULL,
				kind varchar(16) NOT NULL,
				audience varchar(16) NOT NULL,
				text text NOT NULL DEFAULT '',
				links jsonb NOT NULL DEFAULT '[]',
				create_time timestamp NOT NULL
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_case_entry_case_id ON network_name_case_entry (case_id, create_time)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX network_name_case_entry_act_id ON network_name_case_entry (case_id, act_id) WHERE act_id IS NOT NULL
		`),

		// One report, joined to the name's open case. The words go at the case's first review, the address once its sender
		// was told the decision.
		newSqlMigration(`
			CREATE TABLE network_name_report (
				report_id uuid PRIMARY KEY,
				case_id uuid NOT NULL REFERENCES network_name_case (case_id) ON DELETE CASCADE,
				act_id varchar(64) NOT NULL UNIQUE,
				category varchar(16) NOT NULL,
				place varchar(16) NOT NULL,
				text text NULL,
				links jsonb NULL,
				contact_email varchar(256) NULL,
				contact_locale varchar(16) NOT NULL DEFAULT '',
				create_time timestamp NOT NULL
			)
		`),
		newSqlMigration(`
			CREATE INDEX network_name_report_case_id ON network_name_report (case_id, create_time)
		`),

		// A name held still, or hidden from public lists, under a case. One that the agent set ends by itself at expire_time
		// unless a person kept it.
		newSqlMigration(`
			CREATE TABLE network_name_restriction (
				network_name varchar(256) NOT NULL,
				kind varchar(16) NOT NULL,
				case_id uuid NOT NULL REFERENCES network_name_case (case_id) ON DELETE CASCADE,
				set_by varchar(16) NOT NULL,
				set_by_id uuid NULL,
				create_time timestamp NOT NULL,
				expire_time timestamp NULL,
				PRIMARY KEY (network_name, kind, case_id)
			)
		`),

		// A name nobody can have, by a decision.
		newSqlMigration(`
			CREATE TABLE network_name_reserved (
				network_name varchar(256) PRIMARY KEY,
				case_id uuid NULL,
				create_time timestamp NOT NULL
			)
		`),

		// The network that first received mail at an alias, for good: no other network's mail is ever taken there.
		newSqlMigration(`
			CREATE TABLE network_name_mail (
				root varchar(256) NOT NULL,
				alias varchar(256) NOT NULL,
				network_id uuid NOT NULL,
				create_time timestamp NOT NULL,
				PRIMARY KEY (root, alias)
			)
		`),

		// the group's marker (NetworkNamesLinked); it changes nothing
		newCodeMigration(networkNamesMigrationId, func(ctx context.Context) {}),
	}
}
