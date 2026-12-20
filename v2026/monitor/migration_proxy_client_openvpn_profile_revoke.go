// The OpenVPN profiles a hosted proxy's revoke revoked (server
// proxy_client_openvpn_profile_revoke_schema.go,
// model/network_client_proxy_openvpn_model.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// One durable ordinary table, a row per revoked profile, which goes with its
// proxy, and its index by proxy and revoke. Follow the migration's position
// after merges instead of pinning a number. Without it no revoke of a profile
// can commit.
var proxyClientOpenVpnProfileRevokeMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProxyClientOpenVpnProfileRevokeMigrationVersion(),
		"the OpenVPN profiles a proxy's revoke revoked",
		migrationFp2Table("proxy_client_openvpn_profile_revoke"),
		snMainnetMigrationColumns("proxy_client_openvpn_profile_revoke",
			snMainnetMigrationColumn{name: "profile_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "proxy_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "change_id", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "revoke_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("proxy_client_openvpn_profile_revoke",
			"PRIMARY KEY (profile_id)",
			"FOREIGN KEY (proxy_id) REFERENCES proxy_client(proxy_id) ON DELETE CASCADE"),
		migrationFp2Index("proxy_client_openvpn_profile_revoke", "proxy_client_openvpn_profile_revoke_proxy_id_change_id", "proxy_id, change_id", "", false))
})
