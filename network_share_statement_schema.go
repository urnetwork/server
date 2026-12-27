package server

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
