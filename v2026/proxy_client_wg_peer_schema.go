// The WireGuard peers of hosted proxies that were given a config with a shared
// secret (model/network_client_proxy_wg_peer_model.go): one row per key a proxy
// may connect with. A proxy without a row has the one peer its proxy_client row
// names, without a secret, as every proxy had before this table.
//
// A row without an expire time is the proxy's current peer. One with an expire
// time is the peer of the config before it, which goes on working until then;
// its sealed secret is null when that config had none. The secret is sealed
// (model/network_client_proxy_wg_secret.go) and no private key is kept. The row
// of such a replaced peer, with its sealed secret and its address, is deleted
// at the first hourly sweep after its expire time (model
// RemoveExpiredProxyWgPeers).
//
// The rows go with their proxy_client row, by the foreign key, so every path
// that removes a proxy, of this release or the one before it, removes them.
//
// The peers are a table of their own, and not fields of proxy_client_json,
// because a proxy host of a release before this one does not read it: that host
// cannot add such a peer without its secret.
//
// The migration only creates the table, empty. The foreign key takes a short
// lock on proxy_client and scans nothing; the five-second lock bound keeps that
// wait from stalling writes behind a long reader, and a table that exists
// already is left as it is, so a failed lock wait is safe to retry. The running
// release never reads or writes it, so it applies before the deploy of the
// proxy hosts and the api that do.
package server

// The migration's statement. The widths are proxy_client's own.
const proxyClientWgPeerSchemaSql = `
	DO $proxy_client_wg_peer$
	BEGIN
		PERFORM set_config('lock_timeout', '5s', true);
		IF to_regclass('public.proxy_client_wg_peer') IS NULL THEN
			CREATE TABLE proxy_client_wg_peer (
				proxy_id uuid NOT NULL REFERENCES proxy_client(proxy_id) ON DELETE CASCADE,
				client_public_key varchar(128) NOT NULL,
				proxy_host varchar(128) NOT NULL,
				block varchar(128) NOT NULL,
				client_ipv4 bigint NOT NULL,
				proxy_public_key varchar(128) NOT NULL,
				preshared_key_sealed text NULL,
				create_time timestamp NOT NULL,
				expire_time timestamp NULL,
				PRIMARY KEY (proxy_id, client_public_key),
				UNIQUE (proxy_host, block, client_ipv4),
				UNIQUE (proxy_host, block, client_public_key)
			);
		END IF;
	END
	$proxy_client_wg_peer$
`

var proxyClientWgPeerMigration = newSqlMigration(proxyClientWgPeerSchemaSql)

// The version of the migration that creates the table in this binary, found
// by its SQL, so the monitor's contract follows the migration to whatever
// position a merge gives it. Zero when the binary lacks it.
func ProxyClientWgPeerMigrationVersion() int {
	for index, migration := range migrations {
		if sql, ok := migration.(*SqlMigration); ok && sql.sql == proxyClientWgPeerSchemaSql {
			return index + 1
		}
	}
	return 0
}
