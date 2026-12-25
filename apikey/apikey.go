package apikey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/urnetwork/server"
)

type NetworkByApiKey struct {
	ApiKeyId    server.Id
	NetworkId   server.Id
	UserId      server.Id
	NetworkName string
	// in a team network, the membership of the key's creator, whose user is
	// UserId (TEAM-M6-02); nil in a personal network
	MemberId *server.Id
	// §7.8's scopes, which cut what the key's creator may do (TEAM-M6-03);
	// nil for a legacy key, which keeps its creator's whole reach
	Scopes []string
	// an agent key: the key has a policy row (account_api_key_policy), with
	// caps or without. It signs in only on the routes that take an agent key
	// (session.AgentKeyRoute; api/route_authz.go agentKeyRoutes). Its caps,
	// revoke and usage go by ApiKeyId (model/agent_key_model.go).
	Agent bool
}

// Joins an agent key's policy, and leaves out a key it revoked or that is past
// its expiry; $2 is now. A revoked key signs in nowhere, at once (sidecar
// DESIGN-MCP.md §51.5).
const agentKeyPolicyJoinSql = `
	LEFT JOIN account_api_key_policy ON
		account_api_key_policy.api_key_id = account_api_key.api_key_id
`
const agentKeyPolicyLiveSql = `
	account_api_key_policy.revoke_time IS NULL AND
	(account_api_key_policy.expire_time IS NULL OR $2 < account_api_key_policy.expire_time)
`

// The network the key stands for, or nil for no live key: one that does not
// exist, is revoked or has expired. A key's expiry (§7.8) is MG0's column, read
// only where the binary links it, and an agent key's is its policy's; a legacy
// key has none.
//
// In a personal network the key acts as the network's owner, admin_user_id. A
// team's admin_user_id is a synthetic owner of record (D-TEAM-2), so there the
// key acts as its creator's membership, its user and member_id, and a key whose
// creator holds no live membership is no key: it never stands for the owner of
// record (TEAM-M6-02).
func GetNetworkByApiKey(apiKey string, ctx context.Context) *NetworkByApiKey {
	var result *NetworkByApiKey

	if server.SidecarMg6Linked() {
		return getTeamAwareNetworkByApiKey(apiKey, ctx)
	}

	server.Db(ctx, func(conn server.PgConn) {

		apiKeyHash := sha256.Sum256([]byte(apiKey))
		sql := `
			SELECT
				account_api_key.api_key_id,
				network.network_id,
				network.admin_user_id,
				network.network_name,
				account_api_key_policy.api_key_id IS NOT NULL
			FROM account_api_key
			JOIN network ON network.network_id = account_api_key.network_id
			` + agentKeyPolicyJoinSql + `
			WHERE account_api_key.api_key = $1 AND ` + agentKeyPolicyLiveSql
		if server.SidecarMg0Linked() {
			sql = `
				SELECT
					account_api_key.api_key_id,
					network.network_id,
					network.admin_user_id,
					network.network_name,
					account_api_key_policy.api_key_id IS NOT NULL,
					account_api_key.scopes::text
				FROM account_api_key
				JOIN network ON network.network_id = account_api_key.network_id
				` + agentKeyPolicyJoinSql + `
				WHERE
					account_api_key.api_key = $1 AND
					(account_api_key.expire_time IS NULL OR $2 < account_api_key.expire_time) AND
					` + agentKeyPolicyLiveSql
		}
		rows, err := conn.Query(ctx, sql, hex.EncodeToString(apiKeyHash[:]), server.NowUtc())

		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				var r NetworkByApiKey
				var scopesJson *string
				destinations := []any{&r.ApiKeyId, &r.NetworkId, &r.UserId, &r.NetworkName, &r.Agent}
				if server.SidecarMg0Linked() {
					destinations = append(destinations, &scopesJson)
				}
				server.RaisePgResult(rows.Scan(destinations...), err)
				r.Scopes = parseApiKeyScopes(scopesJson)
				result = &r
			}
		})
	})
	return result
}

// GetNetworkByApiKey where the binary links MG6's members and teams.
func getTeamAwareNetworkByApiKey(apiKey string, ctx context.Context) *NetworkByApiKey {
	var result *NetworkByApiKey
	server.Db(ctx, func(conn server.PgConn) {
		apiKeyHash := sha256.Sum256([]byte(apiKey))
		rows, err := conn.Query(
			ctx,
			`
				SELECT
					account_api_key.api_key_id,
					network.network_id,
					network.admin_user_id,
					network.network_name,
					account_api_key_policy.api_key_id IS NOT NULL,
					network_team.network_id IS NOT NULL,
					network_member.user_id,
					network_member.member_id,
					account_api_key.scopes::text
				FROM account_api_key
				JOIN network ON network.network_id = account_api_key.network_id
				LEFT JOIN network_team ON network_team.network_id = network.network_id
				LEFT JOIN network_member ON
					network_member.network_id = network.network_id AND
					network_member.user_id = account_api_key.creator_user_id AND
					NOT network_member.pending
				`+agentKeyPolicyJoinSql+`
				WHERE
					account_api_key.api_key = $1 AND
					(account_api_key.expire_time IS NULL OR $2 < account_api_key.expire_time) AND
				`+agentKeyPolicyLiveSql,
			hex.EncodeToString(apiKeyHash[:]),
			server.NowUtc(),
		)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				var r NetworkByApiKey
				var team bool
				var memberUserId *server.Id
				var memberId *server.Id
				var scopesJson *string
				server.Raise(rows.Scan(
					&r.ApiKeyId,
					&r.NetworkId,
					&r.UserId,
					&r.NetworkName,
					&r.Agent,
					&team,
					&memberUserId,
					&memberId,
					&scopesJson,
				))
				r.Scopes = parseApiKeyScopes(scopesJson)
				if team {
					if memberUserId == nil || memberId == nil {
						// the creator holds no live membership: no key
						return
					}
					r.UserId = *memberUserId
					r.MemberId = memberId
				}
				result = &r
			}
		})
	})
	return result
}

// A key's scopes column, nil for a legacy key's NULL. A column that does not
// parse reaches nothing: an empty, not a nil, list.
func parseApiKeyScopes(scopesJson *string) []string {
	if scopesJson == nil {
		return nil
	}
	scopes := []string{}
	if err := json.Unmarshal([]byte(*scopesJson), &scopes); err != nil {
		return []string{}
	}
	return scopes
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
