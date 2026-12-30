package model

import (
	"bytes"
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The last destination catalog that loaded (server
// provider_egress_catalog_schema.go): the text of a qualityprobe.yml that the
// parse accepted, with the config release it came with.
//
// Hosts take a config release one after the other, so for a while two releases
// store at once. The row only ever moves to a newer release, or to another text
// of the release it holds: a process still on the older one never puts it back.
// A process without a config version, a development one, has no order: it stores
// only where no release did.

// One stored catalog.
type ProviderEgressCatalog struct {
	ConfigVersion string
	Content       []byte
	StoreTime     time.Time
}

// Whether a catalog of configVersion with content takes the stored one's place.
// A newer release with the same text does too: the row then says that the older
// ones are behind it.
func (self *ProviderEgressCatalog) replacedBy(configVersion string, content []byte) bool {
	if self == nil {
		return true
	}
	if self.ConfigVersion == configVersion {
		return !bytes.Equal(self.Content, content)
	}
	return self.ConfigVersion == "" || server.ConfigVersionNewer(configVersion, self.ConfigVersion)
}

// The stored catalog, or nil when none was stored yet.
func GetProviderEgressCatalog(ctx context.Context) *ProviderEgressCatalog {
	var catalog *ProviderEgressCatalog
	server.Db(ctx, func(conn server.PgConn) {
		catalog = scanProviderEgressCatalog(conn.Query(ctx, providerEgressCatalogSql))
	})
	return catalog
}

const providerEgressCatalogSql = `
	SELECT config_version, content, store_time
	FROM provider_egress_catalog
`

// The one row of providerEgressCatalogSql, or nil.
func scanProviderEgressCatalog(result server.PgResult, err error) *ProviderEgressCatalog {
	var catalog *ProviderEgressCatalog
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var content string
			row := &ProviderEgressCatalog{}
			server.Raise(result.Scan(&row.ConfigVersion, &content, &row.StoreTime))
			row.Content = []byte(content)
			catalog = row
		}
	})
	return catalog
}

// Stores a catalog that loaded as the one to fall back to, unless the stored one
// is of a newer release or the same, and reports whether it did. Every process
// offers its file once, so the common case reads the row and ends.
func StoreProviderEgressCatalog(ctx context.Context, configVersion string, content []byte) bool {
	if !GetProviderEgressCatalog(ctx).replacedBy(configVersion, content) {
		return false
	}
	stored := false
	server.Tx(ctx, func(tx server.PgTx) {
		stored = false
		// the first row has nothing to lock, so the lock is the table's name
		server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('provider_egress_catalog'))`))
		if !scanProviderEgressCatalog(tx.Query(ctx, providerEgressCatalogSql)).replacedBy(configVersion, content) {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO provider_egress_catalog (config_version, content, store_time)
				VALUES ($1, $2, $3)
				ON CONFLICT (singleton) DO UPDATE SET
					config_version = EXCLUDED.config_version,
					content = EXCLUDED.content,
					store_time = EXCLUDED.store_time
			`,
			configVersion,
			string(content),
			server.NowUtc(),
		))
		stored = true
	})
	return stored
}
