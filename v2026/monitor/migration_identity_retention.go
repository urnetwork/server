// Identity churn retention (PARTITION-MAINTENANCE-PLAN.md Part D): the retired
// child reap index, and the key history retention custody. Their versions are
// looked up by migration content, since branches merge in any order.
package monitor

import "github.com/urnetwork/server/v2026"

var retiredChildNetworkClientIndexMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.RetiredChildNetworkClientIndexMigrationVersion(),
		"retired child client reap index",
		migrationFp2Index("network_client", "network_client_retired_child_deactivate_time", "deactivate_time, client_id",
			"((NOT active) AND (source_client_id IS NOT NULL))", false))
})

// The record of when a client went, which both key history contracts keep.
var clientKeyGoneArtifactQuery = migrationCatalogValue(func() string {
	return migrationFp2Table("st_client_key_gone") + ` AND ` +
		financialColumnsArtifact("st_client_key_gone", `('client_id','uuid','NO',NULL),('gone_time','timestamp without time zone','NO',NULL)`) + ` AND ` +
		financialConstraintsArtifact("st_client_key_gone", `('PRIMARY KEY (client_id)')`) + ` AND ` +
		financialIndexArtifact("st_client_key_gone", "st_client_key_gone_gone_time", "gone_time")
})

// The history guard keeps its row trigger and gains a truncate trigger, both
// on the replaced body; the client delete trigger records when a client went.
var clientKeyHistoryRetentionArtifactQuery = migrationCatalogValue(func() string {
	return `(` +
		clientKeyGoneArtifactQuery() + ` AND ` +
		financialGuardArtifact("st_client_key_history", "st_client_key_history_immutable", "st_client_key_history_immutable_guard", server.ClientKeyHistoryGuardBodySql(), 27) + ` AND ` +
		financialGuardArtifact("st_client_key_history", "st_client_key_history_truncate_guard", "st_client_key_history_immutable_guard", server.ClientKeyHistoryGuardBodySql(), 34) + ` AND ` +
		financialGuardArtifact("network_client", "st_client_key_retire_on_client_delete", "st_client_key_retire_deleted_client", server.ClientKeyRetireDeletedClientBodySql(), 9) + `)`
})

// The floor migration replaces the guard body this pins, so the floor's
// contract republishes the rest from its version on.
var clientKeyHistoryRetentionMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ClientKeyHistoryRetentionMigrationVersion(),
		"client key history retention for clients that are gone",
		clientKeyHistoryRetentionArtifactQuery()).removedAt(server.ClientKeyHistoryRetentionFloorMigrationVersion())
})

// Both history triggers on the body that reads the floor, the floor function
// with its exact body, and the unchanged record of when a client went. The
// 91-day body is drift from here on, as is a floor with any other body.
var clientKeyHistoryRetentionFloorArtifactQuery = migrationCatalogValue(func() string {
	return `(` +
		clientKeyGoneArtifactQuery() + ` AND ` +
		financialGuardArtifact("st_client_key_history", "st_client_key_history_immutable", "st_client_key_history_immutable_guard", server.ClientKeyHistoryFloorGuardBodySql(), 27) + ` AND ` +
		financialGuardArtifact("st_client_key_history", "st_client_key_history_truncate_guard", "st_client_key_history_immutable_guard", server.ClientKeyHistoryFloorGuardBodySql(), 34) + ` AND ` +
		financialGuardArtifact("network_client", "st_client_key_retire_on_client_delete", "st_client_key_retire_deleted_client", server.ClientKeyRetireDeletedClientBodySql(), 9) + ` AND ` +
		snMainnetMigrationFunction("st_client_key_history_retention_floor()", "interval", "sql", "s", false, server.ClientKeyHistoryRetentionFloorBodySql()) + `)`
})

// The 7-day floor migration replaces the floor body this pins, so the 7-day
// floor's contract republishes the rest from its version on.
var clientKeyHistoryRetentionFloorMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ClientKeyHistoryRetentionFloorMigrationVersion(),
		"client key history retention floor below the contract horizon",
		clientKeyHistoryRetentionFloorArtifactQuery()).removedAt(server.ClientKeyHistoryRetentionSevenDayFloorMigrationVersion())
})

// The 30-day floor contract's artifacts on the 7-day floor body: both history
// triggers on the body that reads the floor, the record of when a client went,
// and the floor function with its exact 7-day body. The 30-day body is drift
// from here on, as is a floor with any other body.
var clientKeyHistoryRetentionSevenDayFloorArtifactQuery = migrationCatalogValue(func() string {
	return `(` +
		clientKeyGoneArtifactQuery() + ` AND ` +
		financialGuardArtifact("st_client_key_history", "st_client_key_history_immutable", "st_client_key_history_immutable_guard", server.ClientKeyHistoryFloorGuardBodySql(), 27) + ` AND ` +
		financialGuardArtifact("st_client_key_history", "st_client_key_history_truncate_guard", "st_client_key_history_immutable_guard", server.ClientKeyHistoryFloorGuardBodySql(), 34) + ` AND ` +
		financialGuardArtifact("network_client", "st_client_key_retire_on_client_delete", "st_client_key_retire_deleted_client", server.ClientKeyRetireDeletedClientBodySql(), 9) + ` AND ` +
		snMainnetMigrationFunction("st_client_key_history_retention_floor()", "interval", "sql", "s", false, server.ClientKeyHistoryRetentionSevenDayFloorBodySql()) + `)`
})

// Registration v2 replaces the history guard body this pins, so registration
// v2's contract republishes the rest from its version on.
var clientKeyHistoryRetentionSevenDayFloorMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ClientKeyHistoryRetentionSevenDayFloorMigrationVersion(),
		"client key history retention floor at 7 days",
		clientKeyHistoryRetentionSevenDayFloorArtifactQuery()).removedAt(server.ClientKeyRegistrationV2MigrationVersion())
})

// The 7-day floor contract's artifacts on registration v2's history guard
// body, which also admits the v1 purge's deletes, and the head's first v2
// generation and its time with the head guard that keeps them. The 7-day
// floor's guard body is drift from here on.
var clientKeyRegistrationV2ArtifactQuery = migrationCatalogValue(func() string {
	return `(` +
		clientKeyGoneArtifactQuery() + ` AND ` +
		financialGuardArtifact("st_client_key_history", "st_client_key_history_immutable", "st_client_key_history_immutable_guard", server.ClientKeyRegistrationV2HistoryGuardBodySql(), 27) + ` AND ` +
		financialGuardArtifact("st_client_key_history", "st_client_key_history_truncate_guard", "st_client_key_history_immutable_guard", server.ClientKeyRegistrationV2HistoryGuardBodySql(), 34) + ` AND ` +
		financialGuardArtifact("network_client", "st_client_key_retire_on_client_delete", "st_client_key_retire_deleted_client", server.ClientKeyRetireDeletedClientBodySql(), 9) + ` AND ` +
		snMainnetMigrationFunction("st_client_key_history_retention_floor()", "interval", "sql", "s", false, server.ClientKeyHistoryRetentionSevenDayFloorBodySql()) + ` AND ` +
		financialColumnsArtifact("st_client_key_head", `('v2_generation','bigint','YES',NULL),('v2_time','timestamp without time zone','YES',NULL)`) + ` AND ` +
		financialGuardArtifact("st_client_key_head", "st_client_key_head_identity", "st_client_key_head_identity_guard", server.ClientKeyRegistrationV2HeadGuardBodySql(), 19) + `)`
})

var clientKeyRegistrationV2MigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ClientKeyRegistrationV2MigrationVersion(),
		"client key history registration v2 step and v1 purge",
		clientKeyRegistrationV2ArtifactQuery())
})

// The redundant unique registration hash constraint of the key history stays
// dropped: a constraint or an index rebuilt under its name is drift.
var clientKeyHistoryRegistrationHashUniqueDropArtifactQuery = migrationCatalogValue(func() string {
	return `(NOT EXISTS (SELECT 1 FROM constraint_artifact
		WHERE table_name = 'st_client_key_history' AND constraint_name = 'st_client_key_history_registration_hash_key') AND ` +
		migrationIndexRemoved("st_client_key_history", "st_client_key_history_registration_hash_key") + `)`
})

var clientKeyHistoryRegistrationHashUniqueDropMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ClientKeyHistoryRegistrationHashUniqueDropMigrationVersion(),
		"redundant unique registration hash of the key history removed",
		clientKeyHistoryRegistrationHashUniqueDropArtifactQuery())
})
