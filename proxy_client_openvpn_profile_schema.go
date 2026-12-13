// The OpenVPN profiles of hosted proxies (model/network_client_proxy_openvpn_model.go,
// proxy repo openvpn.go): one row per profile a proxy accepts. A row without an
// expire time is the proxy's current profile; one with an expire time is the
// profile a new one replaced, which goes on working until then. A revoked
// profile's row is deleted, and so is a replaced one's at the first hourly
// sweep after its expire time (model RemoveExpiredProxyOpenVpnProfiles).
//
// A row keeps what the proxy host checks: the SHA-256 of the profile's client
// certificate and the transport its file names. The client's private key and
// its tls-crypt-v2 key are shown once, in the answer that makes the profile,
// and kept nowhere.
//
// The rows go with their proxy_client row, by the foreign key, so every path
// that removes a proxy removes them.
//
// The migration only creates the table and its indexes, empty, under a
// five-second lock bound; a table that exists already is left as it is. The
// running release never reads or writes it, so it applies before the deploy of
// the proxy hosts and the api that do.
package server

const proxyClientOpenVpnProfileSchemaSql = `
	DO $proxy_client_openvpn_profile$
	BEGIN
		PERFORM set_config('lock_timeout', '5s', true);
		IF to_regclass('public.proxy_client_openvpn_profile') IS NULL THEN
			CREATE TABLE proxy_client_openvpn_profile (
				profile_id uuid NOT NULL PRIMARY KEY,
				proxy_id uuid NOT NULL REFERENCES proxy_client(proxy_id) ON DELETE CASCADE,
				proxy_host varchar(128) NOT NULL,
				block varchar(128) NOT NULL,
				transport varchar(8) NOT NULL,
				certificate_sha256 bytea NOT NULL,
				create_time timestamp NOT NULL,
				expire_time timestamp NULL
			);
			CREATE INDEX proxy_client_openvpn_profile_proxy_id
				ON proxy_client_openvpn_profile (proxy_id);
			CREATE INDEX proxy_client_openvpn_profile_host_block
				ON proxy_client_openvpn_profile (proxy_host, block);
		END IF;
	END
	$proxy_client_openvpn_profile$
`

// The migration's version: its position in the migration list, looked up by its
// SQL, so it follows wherever a merge places it.
func ProxyClientOpenVpnProfileMigrationVersion() int {
	for index, migration := range migrations {
		if sql, ok := migration.(*SqlMigration); ok && sql.sql == proxyClientOpenVpnProfileSchemaSql {
			return index + 1
		}
	}
	return 0
}
