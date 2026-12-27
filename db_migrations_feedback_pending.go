//go:build sidecar_pending

package server

import (
	"context"
	"slices"
)

// MG-F1, the feedback service's tables (db_migrations_feedback.go; FEEDBACK-SYSTEM.md section 4's append-only log as
// DESIGN-COMPUTE §28 amends it), appended after the pending groups' follow-ups so a database with them keeps its
// recorded versions. It only creates tables, a sequence and their indexes, which no running release reads, so it is
// additive (TestSidecarGroupsAreAdditive). Its entries move verbatim at promotion.
func sidecarMgF1Migrations() []any {
	return slices.Concat(
		sidecarMgF1FeedbackMigrations(),
		[]any{
			// the group's marker (SidecarMgF1Linked); it changes nothing
			newCodeMigration(sidecarMgF1MigrationId, func(ctx context.Context) {}),
		},
	)
}

// MG-F1's part, the support service's (SUP-M13-07): support-1's store, read and written by server/feedback alone.
func sidecarMgF1FeedbackMigrations() []any {
	return []any{
		// FB section 3's ids: six digits from 100001, then seven as they grow
		newSqlMigration(`
			CREATE SEQUENCE feedback_entry_id_seq START WITH 100001 MINVALUE 100001
		`),
		// one item of a member's support conversation. member_id is the thread it is filed in, null for the
		// indexer's reports; sender_sidecar_id is its sender, whom the token names. body is the SupportBody as
		// posted (tiers human, released and agent), report the auto tier's report and client fields; both go null
		// when the sender deletes the item or its retention ends (body_removed_time, removed_by), the row with its
		// id and status kept. client_ref is cleared 7 days on (FB section 10.4). status, fixed_in, close_reason,
		// final_time and seq are the item's last event's.
		newSqlMigration(`
			CREATE TABLE feedback_entry (
				entry_id bigint NOT NULL,
				product varchar(32) NOT NULL,
				network_id uuid NOT NULL,
				member_id uuid NULL,
				sender_sidecar_id uuid NOT NULL,
				sender_tagged boolean NOT NULL,
				sender_person boolean NOT NULL,
				tier varchar(16) NOT NULL,
				kind varchar(16) NULL,
				agent varchar(128) NULL,
				agent_where varchar(128) NULL,
				tainted boolean NOT NULL DEFAULT false,
				approved varchar(16) NULL,
				client_ref varchar(32) NULL,
				body bytea NULL,
				report jsonb NULL,
				fingerprint varchar(32) NULL,
				occurrence_count integer NOT NULL DEFAULT 1,
				disclosure integer NOT NULL,
				client_version varchar(64) NULL,
				client_os varchar(16) NULL,
				client_arch varchar(16) NULL,
				harness varchar(32) NULL,
				harness_version varchar(64) NULL,
				status varchar(16) NOT NULL,
				fixed_in varchar(64) NULL,
				close_reason varchar(32) NULL,
				final_time timestamp NULL,
				seq integer NOT NULL,
				create_time timestamp NOT NULL,
				update_time timestamp NOT NULL,
				body_removed_time timestamp NULL,
				removed_by varchar(16) NULL,

				PRIMARY KEY (entry_id),
				CHECK (0 < seq),
				CHECK (0 < occurrence_count),
				CHECK (body_removed_time IS NULL OR (body IS NULL AND report IS NULL))
			)
		`),
		// idempotency: one item per sender and client_ref while the ref is kept
		newSqlMigration(`
			CREATE UNIQUE INDEX feedback_entry_client_ref ON feedback_entry (sender_sidecar_id, client_ref) WHERE client_ref IS NOT NULL
		`),
		// a member's thread, and a network's items by time for the limits and triage
		newSqlMigration(`
			CREATE INDEX feedback_entry_thread ON feedback_entry (product, member_id, entry_id) WHERE member_id IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX feedback_entry_network_time ON feedback_entry (network_id, create_time)
		`),
		// the auto tier's coalescing (FB section 8)
		newSqlMigration(`
			CREATE INDEX feedback_entry_fingerprint ON feedback_entry (network_id, fingerprint, entry_id) WHERE fingerprint IS NOT NULL
		`),
		// the retention sweep: final items still holding bodies, and refs past 7 days
		newSqlMigration(`
			CREATE INDEX feedback_entry_final_time ON feedback_entry (final_time) WHERE final_time IS NOT NULL AND body_removed_time IS NULL
		`),
		newSqlMigration(`
			CREATE INDEX feedback_entry_client_ref_time ON feedback_entry (create_time) WHERE client_ref IS NOT NULL
		`),
		// each member's conversation's last place: its row lock orders the conversation's events
		newSqlMigration(`
			CREATE TABLE feedback_thread (
				product varchar(32) NOT NULL,
				member_id uuid NOT NULL,
				thread_seq bigint NOT NULL,

				PRIMARY KEY (product, member_id),
				CHECK (0 < thread_seq)
			)
		`),
		// an item's events in order (FB section 4), each with the status it left and its place in the member's
		// conversation, which /v1/events reads by cursor. body is a follow-up's SupportBody; note is support's note's
		// text; client_ref a follow-up's or an attachment's, cleared 7 days on. No signature (QD-1485).
		newSqlMigration(`
			CREATE TABLE feedback_event (
				entry_id bigint NOT NULL,
				seq integer NOT NULL,
				product varchar(32) NOT NULL,
				member_id uuid NULL,
				thread_seq bigint NULL,
				event_type varchar(16) NOT NULL,
				status varchar(16) NOT NULL,
				from_status varchar(16) NULL,
				fixed_in varchar(64) NULL,
				close_reason varchar(32) NULL,
				final boolean NOT NULL,
				by_role varchar(16) NOT NULL,
				sender_sidecar_id uuid NULL,
				tier varchar(16) NULL,
				agent varchar(128) NULL,
				client_ref varchar(32) NULL,
				body bytea NULL,
				note text NULL,
				create_time timestamp NOT NULL,

				PRIMARY KEY (entry_id, seq),
				CHECK (0 < seq),
				CHECK ((member_id IS NULL) = (thread_seq IS NULL))
			)
		`),
		newSqlMigration(`
			CREATE UNIQUE INDEX feedback_event_thread ON feedback_event (product, member_id, thread_seq) WHERE member_id IS NOT NULL
		`),
		// a follow-up's idempotency, and the limits' counts by time
		newSqlMigration(`
			CREATE INDEX feedback_event_client_ref ON feedback_event (sender_sidecar_id, client_ref) WHERE client_ref IS NOT NULL
		`),
		newSqlMigration(`
			CREATE INDEX feedback_event_time ON feedback_event (create_time)
		`),
		// a message's bundle and files: sizes, SHA-256 and the key of their bytes in the bucket ops names
		newSqlMigration(`
			CREATE TABLE feedback_attachment (
				entry_id bigint NOT NULL,
				attachment_key varchar(40) NOT NULL,
				seq integer NOT NULL,
				attachment_kind varchar(8) NOT NULL,
				content_type varchar(32) NOT NULL,
				byte_count bigint NOT NULL,
				sha256 bytea NOT NULL,
				blob_key varchar(128) NOT NULL,
				create_time timestamp NOT NULL,
				removed_time timestamp NULL,

				PRIMARY KEY (entry_id, attachment_key),
				CHECK (0 < byte_count)
			)
		`),
		newSqlMigration(`
			CREATE INDEX feedback_attachment_bundle_time ON feedback_attachment (attachment_kind, create_time) WHERE removed_time IS NULL
		`),
		// QD-1970. An auto report coalesces without a new event. Retain its sender's replay key for the same
		// seven days as the first report so an outbox retry does not add another occurrence.
		newSqlMigration(`
			CREATE TABLE feedback_coalesced_ref (
				sender_sidecar_id uuid NOT NULL,
				client_ref varchar(32) NOT NULL,
				entry_id bigint NOT NULL,
				seq integer NOT NULL,
				create_time timestamp NOT NULL,
				PRIMARY KEY (sender_sidecar_id, client_ref)
			)
		`),
		newSqlMigration(`
			CREATE INDEX feedback_coalesced_ref_time ON feedback_coalesced_ref (create_time)
		`),
		// QD-1968. Keep the key until attachment commit or confirmed deletion, with no customer content.
		newSqlMigration(`
			CREATE TABLE feedback_blob_cleanup (
				blob_key varchar(128) PRIMARY KEY,
				due_time timestamp NOT NULL,
				uploading boolean NOT NULL
			)
		`),
		newSqlMigration(`
			CREATE INDEX feedback_blob_cleanup_due ON feedback_blob_cleanup (due_time, blob_key)
		`),
	}
}

// QD-1996. The new columns are nullable so older hosts continue to insert their events, which then wait in the list of
// the person on duty at support (feedback/duty.go; decision 1540): duty_time is when an event left it, NULL while it
// waits, and duty_author who read it.
func sidecarFeedbackTriageMigrations() []any {
	return []any{
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			ALTER TABLE feedback_event
				ADD COLUMN triage_author varchar(128) NULL,
				ADD COLUMN triage_write_id varchar(32) NULL,
				ADD COLUMN duty_author varchar(128) NULL,
				ADD COLUMN duty_time timestamp NULL
		`),
		newSqlMigration(`
			SET LOCAL lock_timeout = '2s';
			CREATE TABLE feedback_pause (
				network_id uuid NOT NULL REFERENCES network (network_id) ON DELETE CASCADE,
				agent varchar(128) NOT NULL,
				author varchar(128) NOT NULL,
				create_time timestamp NOT NULL,
				PRIMARY KEY (network_id, agent)
			)
		`),
		newRestartableOnlineSqlMigration(
			`DROP INDEX CONCURRENTLY IF EXISTS feedback_event_duty`,
			`CREATE INDEX CONCURRENTLY feedback_event_duty ON feedback_event (create_time, entry_id, seq) WHERE duty_time IS NULL`,
			`CREATE INDEX feedback_event_duty ON feedback_event (create_time, entry_id, seq) WHERE duty_time IS NULL`,
		),
		newCodeMigration(sidecarFeedbackTriageMigrationId, func(ctx context.Context) {}),
	}
}
