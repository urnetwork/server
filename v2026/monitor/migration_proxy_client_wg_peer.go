// The hosted proxies' WireGuard peers with a shared secret (server
// proxy_client_wg_peer_schema.go, model/network_client_proxy_wg_peer_model.go)
// belong to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Follow the migration's position after merges instead of pinning a number.
var proxyClientWgPeerMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ProxyClientWgPeerMigrationVersion(),
		"proxy client wireguard peers",
		migrationFp2Table("proxy_client_wg_peer"),
		snMainnetMigrationColumns("proxy_client_wg_peer",
			snMainnetMigrationColumn{name: "proxy_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "client_public_key", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "proxy_host", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "block", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "client_ipv4", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "proxy_public_key", kind: "character varying(128)", notNull: true},
			snMainnetMigrationColumn{name: "preshared_key_sealed", kind: "text"},
			snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "expire_time", kind: "timestamp without time zone"}),
		snMainnetMigrationConstraints("proxy_client_wg_peer",
			"PRIMARY KEY (proxy_id, client_public_key)",
			"FOREIGN KEY (proxy_id) REFERENCES proxy_client(proxy_id) ON DELETE CASCADE",
			"UNIQUE (proxy_host, block, client_ipv4)",
			"UNIQUE (proxy_host, block, client_public_key)"))
})
