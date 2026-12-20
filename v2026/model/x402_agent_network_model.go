package model

// A network an unauthenticated x402 purchase makes (owner 2026-12-18: "Yes,
// 402 before sign-in"; sidecar DESIGN-MCP.md §51.5's self-sign-up, Q-AG-3's
// paid sign-up; the marketplace report's step D2).
//
// An agent with no account pays an agent sku at POST /x402/purchase or
// /x402/agent/<sku>. Once the payment settles, CreateX402AgentNetwork makes an
// agent-only network bound to the paying wallet, in one transaction under the
// settle transaction's lock (the grant's own, x402_controller.go): the user,
// its seedphrase, the network, its referral code and its network_agent row,
// which names the settle transaction under a unique index. A replay of the
// payment finds that row, or the transaction's purchase, and makes nothing:
// one settlement, one network. The paid sign-ups' daily budget counts it, as
// any paid agent sign-up; the per-source limit doesn't (Q-AG-3).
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

	"github.com/urnetwork/server/v2026"
)

// What CreateX402AgentNetwork made.
type X402AgentNetwork struct {
	NetworkId   server.Id
	NetworkName string
	UserId      server.Id
	// shown once
	Seedphrase string
}

// Makes the agent-only network a settled payment bought, bound to payer on
// chain; replay is true, and nothing is made, when the settle transaction
// made a network or bought anything before. A replay answers the network the
// transaction made, its id and name alone, or nil where it made none.
func CreateX402AgentNetwork(ctx context.Context, transaction string, payer string, chain string, now time.Time) (network *X402AgentNetwork, replay bool, returnErr error) {
	settings := DefaultNetworkCreateSeedphraseSettings()
	for attempt := 0; attempt < max(1, settings.NameAttempts); attempt += 1 {
		networkName, err := settings.GenerateName()
		if err != nil {
			return nil, false, err
		}
		var created *X402AgentNetwork
		reclaimed := false
		replay = false
		taken := NetworkNameTx(ctx, func(tx server.PgTx) {
			created = nil
			replay = false
			if transaction != "" {
				// the grant's lock: a replay, and the grant itself, wait here
				server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "x402_settle/"+transaction))
				server.Raise(tx.QueryRow(
					ctx,
					`
						SELECT
							EXISTS (SELECT 1 FROM network_agent WHERE signup_transaction = $1) OR
							EXISTS (SELECT 1 FROM x402_purchase WHERE transaction_id = $1) OR
							EXISTS (SELECT 1 FROM subscription_renewal WHERE market = $2 AND transaction_id = $1) OR
							EXISTS (SELECT 1 FROM transfer_balance WHERE purchase_token = $1)
					`,
					transaction,
					SubscriptionMarketX402,
				).Scan(&replay))
				if replay {
					// the network this settlement made, if it made one: a retried
					// settlement is answered it, and no second key (§51.25)
					result, err := tx.Query(
						ctx,
						`
							SELECT network_agent.network_id, network.network_name
							FROM network_agent
							INNER JOIN network ON network.network_id = network_agent.network_id
							WHERE network_agent.signup_transaction = $1
						`,
						transaction,
					)
					server.WithPgResult(result, err, func() {
						if result.Next() {
							made := &X402AgentNetwork{}
							server.Raise(result.Scan(&made.NetworkId, &made.NetworkName))
							created = made
						}
					})
					return
				}
			}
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

			var signupTransaction *string
			if transaction != "" {
				signupTransaction = &transaction
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_agent (network_id, create_time, paid_signup, signup_transaction, payer_wallet, payer_chain)
					VALUES ($1, $2, true, $3, $4, $5)
				`,
				networkId,
				now,
				signupTransaction,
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
		if replay {
			// the network the settlement made, with no user or seedphrase; nil
			// when the settlement bought for a network that was there already
			return created, true, nil
		}
		if taken || reclaimed || created == nil {
			continue
		}
		CountAgentSignup(AgentSignupResultPaid)
		return created, false, nil
	}
	return nil, false, errSeedphraseNetworkNamesTaken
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
