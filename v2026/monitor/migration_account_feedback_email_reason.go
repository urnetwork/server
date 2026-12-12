// The answer a campaign email's feedback link carried, stored with the
// feedback (server account_feedback_email_reason_schema.go,
// model/account_feedback_model.go), belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
// Without the column the api that stores feedback cannot insert a row. It is
// nullable with no default, so every row stored before it reads NULL.
var accountFeedbackEmailReasonMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.AccountFeedbackEmailReasonSchemaVersion(),
		"the email answer a feedback carries",
		snMainnetMigrationColumns("account_feedback",
			snMainnetMigrationColumn{name: "email_reason", kind: "character varying(32)"}))
})
