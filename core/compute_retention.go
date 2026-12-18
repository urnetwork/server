// The compute ledger reads deletion and preservation decisions on the transaction doing the work.
package core

import (
	"context"
	"time"

	operator "github.com/urnetwork/operator-core"
)

var _ operator.ComputeRetentionTx = (*dbTx)(nil)

// Only a published, unexpired hold protects rows. A legacy hold without a deadline still stands.
// The ledger supplies one bounded page of account ids. Every lookup uses the network key.
func (self *dbTx) ComputePrunableNetworks(ctx context.Context, networkIds []operator.Id, now time.Time) (map[operator.Id]bool, error) {
	rows, err := self.tx.Query(ctx, `
		SELECT page.network_id, deleted.network_id IS NOT NULL
		FROM unnest($1::uuid[]) AS page(network_id)
		LEFT JOIN deleted_network deleted ON deleted.network_id = page.network_id
		WHERE NOT EXISTS (
			SELECT 1 FROM abuse_legal_hold hold
			WHERE hold.network_id = page.network_id AND hold.part = 0
				AND (hold.expire_time IS NULL OR $2 < hold.expire_time)
		)
	`, networkIds, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prunableNetworkIdDeleted := make(map[operator.Id]bool, len(networkIds))
	for rows.Next() {
		var networkId operator.Id
		var deleted bool
		if err := rows.Scan(&networkId, &deleted); err != nil {
			return nil, err
		}
		prunableNetworkIdDeleted[networkId] = deleted
	}
	return prunableNetworkIdDeleted, rows.Err()
}

// A missing network alone says nothing. A deletion record survives every ledger retention window.
func (self *dbTx) ComputeNetworkDeleted(ctx context.Context, networkId operator.Id) (bool, error) {
	var deleted bool
	err := self.tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM deleted_network WHERE network_id = $1)
	`, networkId).Scan(&deleted)
	return deleted, err
}
