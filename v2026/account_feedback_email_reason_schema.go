// The answer a campaign email's feedback link carried, stored with the
// feedback it led to (model/account_feedback_model.go):
// account_feedback.email_reason is one of the emails' reason ids (the
// onboarding feedback email's four, the re-engagement R2 email's five), or
// NULL for a feedback that no email answer led to. The apps send it with the
// feedback (the sdk's FeedbackSendArgs.EmailReason). Before it, a link's why=
// reached only the client events and the server's own events, never the row.
//
// The column is nullable with no default, so PostgreSQL adds it in the
// catalog: no row is rewritten, and every row already stored reads NULL. It is
// added only when absent, under a five-second lock bound, so a failed lock wait
// is safe to retry. The running release names the columns it reads and
// writes, so it neither sees nor needs the column. The width only bounds the
// value; the server stores nothing but the reason ids.
//
// Deploy order: apply this on Main before deploying the api that writes it.
// Feedback sent in between is stored without the reason, as before.
package server

// The migration's statement.
const accountFeedbackEmailReasonSchemaSql = `
	DO $account_feedback_email_reason$
	BEGIN
		PERFORM set_config('lock_timeout', '5s', true);
		ALTER TABLE account_feedback
			ADD COLUMN IF NOT EXISTS email_reason varchar(32) NULL;
	END
	$account_feedback_email_reason$
`

var accountFeedbackEmailReasonSchemaMigration = newSqlMigration(accountFeedbackEmailReasonSchemaSql)

// The version of the migration that adds the column in this binary, found by
// its SQL, so the monitor's contract follows the migration to whatever
// position a merge gives it. Zero when the binary lacks it.
func AccountFeedbackEmailReasonSchemaVersion() int {
	for index, migration := range migrations {
		if sql, ok := migration.(*SqlMigration); ok && sql.sql == accountFeedbackEmailReasonSchemaSql {
			return index + 1
		}
	}
	return 0
}
