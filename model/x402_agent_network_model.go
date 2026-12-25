package model

// A network an unauthenticated x402 purchase makes (owner 2026-12-18: "Yes,
// 402 before sign-in"; sidecar DESIGN-MCP.md §51.5's self-sign-up, Q-AG-3's
// paid sign-up; the marketplace report's step D2).
//
// An agent with no account pays an agent sku at POST /x402/purchase or
// /x402/agent/<sku>. Once the payment verified, CreateX402AgentNetwork makes
// an agent-only network bound to the paying wallet, in one transaction: the
// user, its seedphrase, the network, its referral code and its network_agent
// row. Only then does the payment settle, so a create that fails takes no
// money; BindX402AgentNetworkTransaction then names the settle transaction in
// the network_agent row, under a unique index and the transaction's lock (the
// grant's own, x402_controller.go). A replay of the payment finds that row,
// or the transaction's purchase, and binds and answers nothing: one
// settlement, one network. The paid sign-ups' daily budget counts it, as any
// paid agent sign-up; the per-source limit counts it only for a sku under the
// minimum to skip it (Q-AG-3; owner 2026-12-20: "Minimum $3 to skip limit").
//
// The agent gets the network's seedphrase and an agent key once, in the
// purchase's answer (CreateAgentKeyForNetwork); nothing stores either in a
// readable form.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/tyler-smith/go-bip39"

	"github.com/urnetwork/server"
)

// What CreateX402AgentNetwork made.
type X402AgentNetwork struct {
	NetworkId   server.Id
	NetworkName string
	UserId      server.Id
	// shown once
	Seedphrase string
}

// Makes the agent-only network a verified payment is to buy, bound to payer
// on chain, with no settle transaction yet: the payment has not moved, and
// settles only once this committed, so a create that fails or panics takes no
// money. BindX402AgentNetworkTransaction binds the settle transaction to it
// once the payment settled. A network whose payment then does not settle, or
// whose settle transaction was another's, stays unbound: no credential of it
// was ever answered.
func CreateX402AgentNetwork(ctx context.Context, payer string, chain string, now time.Time) (network *X402AgentNetwork, returnErr error) {
	settings := networkCreateSeedphraseSettingsOrDefault()
	for attempt := 0; attempt < max(1, settings.NameAttempts); attempt += 1 {
		networkName, err := settings.GenerateName()
		if err != nil {
			return nil, err
		}
		var created *X402AgentNetwork
		reclaimed := false
		taken := NetworkNameTx(ctx, func(tx server.PgTx) {
			created = nil
			reclaimed = networkNameInReclaimCooldown(ctx, tx, networkName)
			if reclaimed {
				return
			}

			entropy, err := bip39.NewEntropy(256)
			server.Raise(err)
			seedphrase, err := bip39.NewMnemonic(entropy)
			server.Raise(err)

			userId := server.NewId()
			networkId := server.NewId()
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_user (user_id, user_name, auth_type) VALUES ($1, $2, $3)`,
				userId, networkName, AuthTypeSeedphrase,
			))
			server.Raise(CreateSeedphraseAuthInTx(tx, ctx, userId, seedphrase))
			RaiseNetworkNameWrite(tx.Exec(
				ctx,
				`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
				networkId, networkName, userId,
			))
			CreateNetworkReferralCodeInTx(ctx, tx, networkId)

			// a paid sign-up: it counts on the paid sign-ups' budget from here
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_agent (network_id, create_time, paid_signup, payer_wallet, payer_chain)
					VALUES ($1, $2, true, $3, $4)
				`,
				networkId,
				now,
				payer,
				chain,
			))
			created = &X402AgentNetwork{
				NetworkId:   networkId,
				NetworkName: networkName,
				UserId:      userId,
				Seedphrase:  seedphrase,
			}
		})
		if taken || reclaimed || created == nil {
			continue
		}
		return created, nil
	}
	return nil, errSeedphraseNetworkNamesTaken
}

// Binds the settle transaction of the payment that bought networkId (made by
// CreateX402AgentNetwork) to it, once per transaction, under the
// transaction's lock (the grant's own, x402_controller.go). replay is true,
// and nothing is bound, when the transaction made another network or bought
// anything for another before: madeBy is then the network it made, its id
// and name alone, or nil where it made none. A retried settlement is answered
// that network, and no second key (§51.25).
func BindX402AgentNetworkTransaction(ctx context.Context, networkId server.Id, transaction string) (madeBy *X402AgentNetwork, replay bool) {
	if transaction == "" {
		return nil, false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		madeBy = nil
		replay = false
		// the grant's lock: a replay, and the grant itself, wait here
		server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "x402_settle/"+transaction))
		result, err := tx.Query(
			ctx,
			`
				SELECT network_agent.network_id, network.network_name
				FROM network_agent
				INNER JOIN network ON network.network_id = network_agent.network_id
				WHERE network_agent.signup_transaction = $1 AND network_agent.network_id <> $2
			`,
			transaction,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				made := &X402AgentNetwork{}
				server.Raise(result.Scan(&made.NetworkId, &made.NetworkName))
				madeBy = made
			}
		})
		if madeBy != nil {
			replay = true
			return
		}
		server.Raise(tx.QueryRow(
			ctx,
			`
				SELECT
					EXISTS (SELECT 1 FROM x402_purchase WHERE transaction_id = $1 AND network_id <> $3) OR
					EXISTS (SELECT 1 FROM subscription_renewal WHERE market = $2 AND transaction_id = $1 AND network_id <> $3) OR
					EXISTS (SELECT 1 FROM transfer_balance WHERE purchase_token = $1 AND network_id <> $3)
			`,
			transaction,
			SubscriptionMarketX402,
			networkId,
		).Scan(&replay))
		if replay {
			return
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_agent SET signup_transaction = $2 WHERE network_id = $1`,
			networkId,
			transaction,
		))
	})
	return
}

// Mints an agent key for the network with no session: the key an
// unauthenticated purchase answers with, once. policy may be nil.
func CreateAgentKeyForNetwork(ctx context.Context, networkId server.Id, name string, policy *AgentKeyPolicyArgs) (apiKeyId server.Id, apiKey string, returnErr error) {
	now := server.NowUtc()
	var agentPolicy *AgentKeyPolicy
	if policy != nil {
		var policyErr *AgentKeyPolicyError
		if _, policyErr = policy.policy(server.Id{}, networkId, now); policyErr != nil {
			return server.Id{}, "", policyErr
		}
	}
	server.Tx(ctx, func(tx server.PgTx) {
		apiKeyId = server.NewId()
		var err error
		apiKey, err = generateApiKey()
		if err != nil {
			returnErr = err
			return
		}
		apiKeyHash := sha256.Sum256([]byte(apiKey))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO account_api_key (api_key_id, network_id, api_key, name) VALUES ($1, $2, $3, $4)`,
			apiKeyId,
			networkId,
			hex.EncodeToString(apiKeyHash[:]),
			name,
		))
		if server.SidecarMg6Linked() {
			// a Team's key works while its creator is a member (apikey): the
			// Team month the purchase bought made the agent's account its Owner
			// before the key. No Team, no creator, as before.
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE account_api_key
					SET creator_user_id = network_member.user_id
					FROM network_member
					WHERE
						account_api_key.api_key_id = $1 AND
						network_member.network_id = account_api_key.network_id AND
						network_member.role = $2 AND
						NOT network_member.pending
				`,
				apiKeyId,
				NetworkMemberRoleOwner,
			))
		}
		if policy != nil {
			agentPolicy, _ = policy.policy(apiKeyId, networkId, now)
		} else {
			// a policy row with no caps makes it an agent key: its clients are
			// recorded and its revoke removes them
			agentPolicy = &AgentKeyPolicy{ApiKeyId: apiKeyId, NetworkId: networkId, UpdateTime: now}
		}
		setAgentKeyPolicyInTx(ctx, tx, agentPolicy)
		oweSecurityApiKeyNoticeInTx(ctx, tx, networkId, newSecurityApiKeyChange(ctx, SecurityApiKeyCreated, name, nil))
	})
	return
}
