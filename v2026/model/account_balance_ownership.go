package model

import "github.com/urnetwork/server/v2026"

// The ownership keys of the networks' account_balance rows. A transaction that
// writes an account total holds its key.
func accountBalanceOwnershipKeys(networkIds []server.Id) []server.PgOwnershipKey {
	keys := make([]server.PgOwnershipKey, len(networkIds))
	for index, networkId := range networkIds {
		keys[index] = server.NewPgOwnershipKey("account_balance", networkId)
	}
	return keys
}
