// The OpenVPN profiles of hosted proxies (server
// proxy_client_openvpn_profile_schema.go,
// model/network_client_proxy_openvpn_model.go) belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
var proxyClientOpenVpnProfileMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProxyClientOpenVpnProfileMigrationVersion(),
		"proxy client openvpn profiles",
		migrationFp2Table("proxy_client_openvpn_profile"),
		snMainnetMigrationColumns("proxy_client_openvpn_profile",
			snMainnetMigrationColumn{name: "profile_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "proxy_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "proxy_host", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "block", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "transport", kind: "character varying(8)", notNull: true},
			snMainnetMigrationColumn{name: "certificate_sha256", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "expire_time", kind: "timestamp without time zone"}),
		snMainnetMigrationConstraints("proxy_client_openvpn_profile",
			"PRIMARY KEY (profile_id)",
			"FOREIGN KEY (proxy_id) REFERENCES proxy_client(proxy_id) ON DELETE CASCADE"),
		migrationFp2Index("proxy_client_openvpn_profile", "proxy_client_openvpn_profile_proxy_id", "proxy_id", "", false),
		migrationFp2Index("proxy_client_openvpn_profile", "proxy_client_openvpn_profile_host_block", "proxy_host, block", "", false))
})
