package server

// The OpenVPN profiles a hosted proxy's revoke revoked
// (model/network_client_proxy_openvpn_model.go RevokeProxyOpenVpnProfiles; owner
// 2026-12-15: a repeated revoke answers as the first did). A revoke deletes the
// profiles' rows from proxy_client_openvpn_profile, which is what the proxy
// hosts read, so the row alone could not tell a profile the proxy's revoke
// already revoked from an id that was never the proxy's: a revoke whose answer
// was lost and was sent again read as a refusal. The revoke records here, in
// its own transaction, each profile it deleted, with the change row it wrote,
// so a repeat names the same profiles and writes nothing.
//
// A row keeps the profile and proxy ids, the revoke's change row id, which
// orders the proxy's revokes and groups the profiles of one, and when it was
// revoked; nothing about the client. The rows go with their proxy_client row,
// by the foreign key, so every path that removes a proxy removes them: at most
// one row for each profile the proxy was given, and a proxy gets at most 20 a
// day.
//
// A new table and its index, created only when absent, under a five-second
// lock bound. The foreign key takes a short lock on proxy_client and scans
// nothing. The running release never reads or writes it. Apply before
// deploying the api that writes it.
const proxyClientOpenVpnProfileRevokeSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS proxy_client_openvpn_profile_revoke (
		profile_id uuid NOT NULL PRIMARY KEY,
		proxy_id uuid NOT NULL REFERENCES proxy_client(proxy_id) ON DELETE CASCADE,
		change_id bigint NOT NULL,
		revoke_time timestamp NOT NULL
	);
	CREATE INDEX IF NOT EXISTS proxy_client_openvpn_profile_revoke_proxy_id_change_id
		ON proxy_client_openvpn_profile_revoke (proxy_id, change_id);
`

// The position of the migration, for its tests and the monitor's contract.
func ProxyClientOpenVpnProfileRevokeMigrationVersion() int {
	return sqlMigrationVersion(proxyClientOpenVpnProfileRevokeSchemaSql)
}
