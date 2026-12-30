package apikey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"fmt"

	"github.com/urnetwork/server/v2026"
)

type NetworkByApiKey struct {
	NetworkId   server.Id
	UserId      server.Id
	NetworkName string
	// the key's own id: an agent key's caps, revoke and usage are its
	// (model/agent_key_model.go)
	ApiKeyId server.Id
	// an agent key: the key has a policy row (account_api_key_policy), with
	// caps or without. It signs in only on the routes that take an agent key
	// (session.AgentKeyRoute; api/route_authz.go agentKeyRoutes).
	Agent bool
}

// The network the key stands for, or nil for a key that does not exist, is
// revoked or has expired (sidecar DESIGN-MCP.md §51.5: a revoked key signs in
// nowhere, at once; past its expiry, nowhere).
func GetNetworkByApiKey(apiKey string, ctx context.Context) *NetworkByApiKey {
	var result *NetworkByApiKey

	server.Db(ctx, func(conn server.PgConn) {

		apiKeyHash := sha256.Sum256([]byte(apiKey))
		rows, err := conn.Query(
			ctx,
			`
				SELECT
					network.network_id,
					network.admin_user_id,
					network.network_name,
					account_api_key.api_key_id,
					account_api_key_policy.api_key_id IS NOT NULL
				FROM account_api_key
				JOIN network ON network.network_id = account_api_key.network_id
				LEFT JOIN account_api_key_policy ON
					account_api_key_policy.api_key_id = account_api_key.api_key_id
				WHERE account_api_key.api_key = $1 AND
					account_api_key_policy.revoke_time IS NULL AND
					(account_api_key_policy.expire_time IS NULL OR $2 < account_api_key_policy.expire_time)
			`,
			hex.EncodeToString(apiKeyHash[:]),
			server.NowUtc(),
		)

		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				var r NetworkByApiKey
				server.RaisePgResult(rows.Scan(
					&r.NetworkId,
					&r.UserId,
					&r.NetworkName,
					&r.ApiKeyId,
					&r.Agent,
				), err)
				result = &r
			}
		})
	})

	return result
}

type CreateApiKeyResult struct {
	Id     server.Id `json:"id,omitempty"`
	ApiKey string    `json:"api_key,omitempty"`
}

func Testing_CreateApiKey(networkId server.Id, ctx context.Context) (result *CreateApiKeyResult, err error) {
	var apiKeyId server.Id
	var apiKey string

	server.Tx(ctx, func(tx server.PgTx) {
		apiKeyId = server.NewId()

		var keyErr error
		apiKey, keyErr = generateApiKey()
		if keyErr != nil {
			err = keyErr
			return
		}

		apiKeyHash := sha256.Sum256([]byte(apiKey))
		// a failed insert raises, which ends the transaction at once
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO account_api_key
				(
					api_key_id,
					network_id,
					api_key,
					name
				)
				VALUES ($1, $2, $3, $4)
			`,
			apiKeyId,
			networkId,
			hex.EncodeToString(apiKeyHash[:]),
			"testkey",
		))
	})

	if err != nil {
		return nil, err
	}

	return &CreateApiKeyResult{
		Id:     apiKeyId,
		ApiKey: apiKey,
	}, nil
}

// for testing
func generateApiKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	e := base32.HexEncoding.WithPadding(base32.NoPadding)
	return fmt.Sprintf("urn_%s", e.EncodeToString(b)), nil
}
